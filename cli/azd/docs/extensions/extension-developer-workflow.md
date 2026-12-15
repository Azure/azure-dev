# Building and publishing extensions

[Extension documentation](extension-framework.md) | [Architecture overview](../../../../docs/architecture/extension-framework.md)

The `azd` developer extension (`azd x`) handles the day-to-day loop of building, testing, releasing, and publishing an extension. This page walks through its commands, the expected project layout for each language, and the release and publishing workflows.

## Developer extension

The easiest way to get started building extensions is to install the `azd` Developer extension.

> [!IMPORTANT]
> Ensure you have added the `dev` extension source to your `azd` configuration
>
> [Configure dev extension source](extension-management.md#dev-experimental-registry)

```bash
# Install the `azd` developer extension
azd extension install microsoft.azd.extensions
```

Once installed the extension registers a suite of commands under the `x` namespace.

> [!NOTE]
> Having issues or have some ideas to improve the `azd` developer extension?
>
> Just [log an issue](https://github.com/Azure/azure-dev/issues) in the `azure/azure-dev` repo.

### Commands

`init` - Initialize a new extension project.

> [!TIP]
> You'll typically want to run this command inside the `azd/cli/extensions` directory.

Usage: `azd x init`

- Collects information for the extension and scaffolds an extension in a specified language of choice.
- Go is the recommended language and is preselected in the language prompt; it has the most complete and actively maintained template.
- Creates local extension source if it doesn't already exist
- Builds initial binaries for extension
- Packs extension
- Publishes extension to local extension source
- Installs the extension locally for immediate use

Flags (all values are prompted for when omitted):

- `--no-prompt` requires `--id`, `--name`, `--capabilities` and `--language`, except with standalone `--registry`.
- `--internal --no-prompt` requires `--id`, `--name`, `--capabilities` and `--codeowners`; the language defaults to Go.

- `--id` - The extension identifier, for example `contoso.extension`.
- `--name` - The display name for the extension.
- `--namespace` - The namespace used to invoke the extension commands.
- `--capabilities` - Comma-separated list of extension capabilities.
- `--language` - The programming language for the extension: `go` (recommended), `dotnet`, `javascript` or `python`.
- `--tags` - Optional tags for the extension (max 10 tags, 64 characters each).
- `--registry, -r` - Creates the local extension source registry without scaffolding an extension.
- `--internal` - Scaffolds the additional files required by Azure internal extension development (CI build/test scripts, lint workflow, release pipeline and a CODEOWNERS entry). Must be run from inside a clone of `Azure/azure-dev` and currently supports Go only.
- `--codeowners` - GitHub handles or teams used for the generated CODEOWNERS entry when `--internal` is set.

---

`build` - Build the binary for the extension.

Usage: `azd x build`

- `-C, --cwd` - The extension directory, inherited from azd's global flag (defaults to the current directory).
- `--all` - Builds binaries for all supported operating systems and architecture.
- `--output, -o` - Path to the output directory, defaults to `./bin`.
- `--skip-install` - When skips local installation after successful build.

---

`watch` - Watches the extension directory for changes and automatically rebuilds and installs extension

Usage: `azd x watch`

- `-C, --cwd` - The extension directory, inherited from azd's global flag (defaults to the current directory).

---

`pack` - Package your extension to prepare for publishing.

Usage: `azd x pack`

- `-C, --cwd` - The extension directory, inherited from azd's global flag (defaults to the current directory).
- `--input, -i` - Path to the input directory that contains binary files.
- `--output, -o` - Path to the artifacts output directory, defaults to local `azd` artifacts path, `~/.azd/registry`.
- `--rebuild` - When set forces a rebuild before packaging.

---

`release` - Create a new Github release for the extension.

Usage: `azd x release --repo {owner}/{name}`

- `-C, --cwd` - The extension directory, inherited from azd's global flag (defaults to the current directory).
- `--artifacts` - Path to the artifacts to upload for the release, defaults to local `azd` artifacts path, `~/.azd/registry`.
- `--repo` - The Github repo name in `{owner}/{repo}` format.
- `--title, -t` - The name of the release, defaults to extension name plus version.
- `--prerelease` - When set marks the release as a prerelease.
- `--draft, -d` - When set marks the release a draft
- `--notes, -n` - The release notes for the release, defaults to using contents of `CHANGELOG.md` within extension directory.
- `--version, -v` - The version of the release, defaults to extension version from extension manifest
- `--confirm` - When set bypasses confirmation prompts before release

---

`publish` - Updates the extension source registry with new metadata.

Usage: `azd x publish --repo {owner}/{name}`

- `-C, --cwd` - The extension directory, inherited from azd's global flag (defaults to the current directory).
- `--registry, -r` - The path to the registry.json file to update, defaults to local extension registry
- `--repo` - The Github repo name in `{owner}/{repo}` format.
- `--version, -v` - The version of the release, defaults to extension version from extension manifest

---

## Extension structure overview

When you create a new extension using `azd x init`, it generates a directory structure with several important files:

```
contoso.azd.samples.<language>/
├── bin/                    # Contains built binaries
├── build.ps1               # Windows build script
├── build.sh                # Unix build script
├── CHANGELOG.md            # Version history and release notes
├── extension.yaml          # Extension metadata and capabilities
├── README.md               # Documentation for your extension
└── <language-specific>     # Source code files specific to the chosen language
```

Key files in the extension structure:

- **extension.yaml**: Defines metadata, capabilities, and commands for your extension
- **CHANGELOG.md**: Documents changes between versions (used for release notes)
- **build scripts**: Language-specific scripts for building your extension

Each supported language has a slightly different structure:

### Go extension structure
```
├── go.mod                  # Go module definition
├── go.sum                  # Go dependency checksums
├── main.go                 # Entry point for the extension
└── internal/               # Internal implementation code
```

### .NET extension structure
```
├── <ExtensionName>.csproj  # .NET project file
├── Program.cs              # Entry point for the extension
└── Commands/               # Command implementations
```

### Python extension structure
```
├── pyproject.toml          # Python project configuration
├── requirements.txt        # Python dependencies
├── setup.py                # Package setup script
├── __main__.py             # Entry point for the extension
└── src/                    # Source code directory
```

### JavaScript extension structure
```
├── package.json            # NPM package configuration
├── package-lock.json       # NPM dependency locks
├── index.js                # Entry point for the extension
└── src/                    # Source code directory
```

## Version upgrade path

Managing versions of your extension is an important part of the development process. Here's how to properly upgrade your extension version:

1. **Update Version Number**:
   - Modify the `version` field in your `extension.yaml` file
   - Follow [Semantic Versioning](https://semver.org/) (MAJOR.MINOR.PATCH)

2. **Document Changes**:
   - Update your `CHANGELOG.md` with details about what's new or fixed
   - Include any breaking changes or migration notes

3. **Build, Package and Test**:
   ```bash
   azd x build --all     # Build for all platforms
   azd x pack            # Package the extension
   ```

4. **Release the New Version**:
   ```bash
   azd x release --repo <owner>/<repo>
   ```

5. **Publish to Registry**:
   ```bash
   azd x publish --repo <owner>/<repo>
   ```

### Version compatibility

- **Major Version Changes (1.0.0 → 2.0.0)**: Indicates breaking changes
- **Minor Version Changes (1.0.0 → 1.1.0)**: Adds new features while maintaining backward compatibility
- **Patch Version Changes (1.0.0 → 1.0.1)**: Includes bug fixes with no feature changes

When upgrading across major versions, users may need to adapt to API changes. Document these changes clearly in your `CHANGELOG.md`.

## GitHub authentication requirements

When using the `release` and `publish` commands that interact with GitHub repositories, you'll need proper authentication:

1. Ensure you're authenticated with GitHub before attempting to create releases
2. Use a Personal Access Token (PAT) with appropriate permissions:
   - For `azd x release`: `repo` scope permissions
   - For `azd x publish`: `repo` scope permissions

You can authenticate with GitHub using:

```bash
# Login with your GitHub credentials
gh auth login

# Or set the GITHUB_TOKEN environment variable
export GITHUB_TOKEN=your_personal_access_token
```

> [!NOTE]
> Releases and publishing will fail without proper GitHub authentication.

## Publishing workflow

The publishing process for `azd` extensions involves multiple steps:

1. **Build** the extension for all target platforms
2. **Package** the extension artifacts
3. **Release** the extension to GitHub
4. **Publish** the extension to a registry

Each step can be performed manually or combined in a single script for automation:

```bash
# Complete publishing workflow example
cd path/to/your/extension
azd x pack --rebuild
azd x release --repo owner/repo
azd x publish --repo owner/repo
```

### Cross-platform support

When publishing an extension, the system automatically generates binaries and packages for multiple platforms:
- Windows (AMD64, ARM64)
- Linux (AMD64, ARM64)
- macOS/Darwin (AMD64, ARM64)

This ensures your extension can be used across different operating systems and architectures without additional configuration.

## Troubleshooting

Common issues you might encounter when developing and publishing extensions:

### Build issues

- **Language-Specific Dependencies**: Ensure all required dependencies for your language are installed
- **Platform Compatibility**: Test on the platforms you're targeting
- **Build Times**: Python extensions take significantly longer to build (~4 minutes) compared to Go (~15 seconds)

### Release issues

- **GitHub Authentication**: Verify your GitHub token has proper permissions
- **Version Conflicts**: Ensure you're not trying to release a version that already exists
- **Release Asset Size**: Large extensions may take longer to upload

### Publishing issues

- **Registry Conflicts**: Check if the extension ID already exists in the registry
- **Permission Denied**: Verify your GitHub token has proper permissions
- **Registry Schema Validation**: Ensure your extension manifest follows the schema

## Snapshot testing for extensions

Extension commands are included in CLI snapshot tests (`TestUsage` and `TestFigSpec`) to ensure they appear in help output and VS Code IntelliSense. Tests run in an **isolated environment** (temporary `AZD_CONFIG_DIR`) that installs all extensions from `registry.json`, generates snapshots, then cleans up.

Update snapshots when modifying `registry.json` or extension commands:

```bash
# From cli/azd directory
UPDATE_SNAPSHOTS=true go test ./cmd -run TestUsage
UPDATE_SNAPSHOTS=true go test ./cmd -run TestFigSpec
```

The [ext-registry-ci workflow](/.github/workflows/ext-registry-ci.yml) runs these tests automatically when `registry.json` is modified in a PR.

## Developer workflow

The following are the most common developer workflow for developing extensions.

### Creating a new extension

1. Run `azd x init` to start a new extension

### Developing an extension

1. Navigate to the extension folder `azd/cli/extensions/{EXTENSION_ID}`
1. Run `azd x watch` during development to automatically build and install local updates
1. Run `azd x build` incrementally build & install local version

### Validate, release and publish development extension

1. Create a new feature branch for the extension `git checkout -b <branch-name>`
1. Modify the extension code as needed
1. Update the version parameter within the `extension.yaml` file.
1. Run `azd x pack --rebuild`
1. Run `azd x release --prerelease` to create new Github release for the extension
1. Run `azd x publish --registry ../registry.json` to publish the new version metadata into the registry
1. Commit and push the changes to the forked repo.

To share the forked registry with others just provide the raw github link to the `azd/cli/extensions/registry.json` file.

### Validate, release and publish official extension

1. Follow above steps for validating, releasing & publishing development extension
1. Push the local changes `git push <remote> <branch-name> -u`
1. Create PR for the changes within `azure/azure-dev` repo

> [!IMPORTANT]
> Make sure modifications to the `registry.json` file are NOT included on extension code PR.
> Changes to the `registry.json` file should be made after code changes have been merged.

#### After PR has been merged

1. Create a new branch to publish registry changes `git checkout -b <branch-name>`
1. Run `azd x publish --registry ../registry.json` to publish the new version metadata into the registry
1. Commit the changes to the local branch, `git commit -am "<description>"`
1. Create PR for the changes within `azure/azure-dev` repo

Once PR has been merged the extension updates are now live in the official `azd` extension source registry.
