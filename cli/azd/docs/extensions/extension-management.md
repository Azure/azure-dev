# Extension management commands

[Extension documentation](extension-framework.md) | [Architecture overview](../../../../docs/architecture/extension-framework.md)

Use these `azd extension` commands to add extension sources and to find, install, update, and remove extensions. For how `azd` resolves versions and sources behind these commands, see [resolution and versioning](extension-resolution-and-versioning.md).

## Managing extensions

### Extension sources

Extension sources are file or URL based manifests that provide a registry of available `azd` extensions.
Users can add custom extension sources that connect to private, local, or public registries.
Extension sources are an equivalent concept to Nuget or NPM feeds.

Extension registries must adhere to the [official extension registry schema](https://github.com/Azure/azure-dev/blob/main/cli/azd/extensions/registry.schema.json).

#### Official registry

The official extension source registry is pre-configured in `azd` and is hosted at [https://aka.ms/azd/extensions/registry](https://aka.ms/azd/extensions/registry).

The registry is hosted in the [`azd` github repo](https://github.com/Azure/azure-dev/blob/main/cli/azd/extensions/registry.json).

If you previously removed it and want to add it back:

```bash
azd extension source add -n azd -t url -l "https://aka.ms/azd/extensions/registry"
```

> **Note:** When the `registry.json` file is modified, CI automatically runs snapshot tests to ensure extension commands are properly documented in CLI help output and VS Code IntelliSense. See [Snapshot Testing for Extensions](extension-developer-workflow.md#snapshot-testing-for-extensions) for details.

#### Dev (experimental) registry

> [!CAUTION]
> Extensions hosted in the dev registry are unsigned. They come with **no stability guarantees** and are **not covered by Azure support**. Expect breaking changes, rough edges, and possible removal without notice.

A shared development registry can be added to your `azd` configuration.
This registry contains experimental extensions, community contributions not yet vetted, pre-release builds, and extensions used for internal testing before shipping to the official registry.
The registry is hosted in the [`azd` GitHub repo](https://github.com/Azure/azure-dev/blob/main/cli/azd/extensions/registry.dev.json).

To opt-in for the development registry run the following command:

```bash
# Add a new extension source name 'dev' to your `azd` configuration.
azd extension source add -n dev -t url -l "https://aka.ms/azd/extensions/registry/dev"
```

Extensions installed from the dev registry are automatically promoted to the main registry when a newer version becomes available there. See the [Dev/Experimental Extension Registry](./extension-resolution-and-versioning.md#devexperimental-extension-registry) section for full details on stability expectations, submission guidelines, promotion behavior, and troubleshooting.

A separate **nightly** registry distributes always-latest, automatically built snapshots of Azure internal extensions (signed on Windows/macOS, built from `main`). To opt in:

```bash
# Add a new extension source name 'nightly' to your `azd` configuration.
azd extension source add -n nightly -t url -l "https://raw.githubusercontent.com/Azure/azure-dev/nightly/cli/azd/extensions/registry.nightly.json"
```

See the [Nightly Extension Registry](./extension-resolution-and-versioning.md#nightly-extension-registry) section for version semantics, promotion behavior, and caveats.

#### `azd extension source list`

Displays a list of installed extension sources.

#### `azd extension source add [flags]`

Adds a new named extension source to the global `azd` configuration.

- `-l, --location` The location of the extension source.
- `-n, --name` The name of the extension source. Names must contain 1 to 64 lowercase ASCII letters, digits, hyphens, or underscores, and must begin and end with a letter or digit. `bundle` is reserved.
- `-t, --type` The type of extension source. Supported types are `file` and `url`.

#### `azd extension source remove <name>`

Removes an extension source with the specified named argument

### Extension management

Extensions are a collection of executable artifacts that extend or enhance functionality within `azd`.

#### `azd extension list [flags]`

Lists matching extensions from one or more extension sources.

- `--installed` When set displays a list of installed extensions.
- `-s, --source` Filters by registered source name or registry location (URL or file path). Locations are queried read-only and are not registered. Extensions from an unregistered location show the location itself in the `SOURCE` column.
- `--tags` Allows filtering extensions by tags (e.g., AI, test)

#### `azd extension show <extension-id> [flags]`

Shows versions, compatibility, dependencies, and installed dependents. Dependency installs have a separate `Installed as: Dependency` row.

Prefers the installed source when several sources match. If no registry lists the extension, uses installed metadata. Legacy dependency details require matching source and version metadata.

If registry lookup returns an error and no `--source` was specified, installed extensions are shown from local metadata with a warning. Registry-only fields, such as the latest available version, are omitted. Cancellation and explicit source requests do not use this fallback.

- `-s, --source` Uses a registered source name or registry location (URL or file path). Locations are queried read-only and are not registered.

#### `azd extension install <extension-ids> [flags]`

Installs one or more extensions from any configured extension source.

- `-v, --version` Specifies the exact version to install. It cannot be used with an extension bundle.
- `-s, --source` Specifies the extension source used for installations. In addition to registered source names, this accepts a registry location (URL or file path). `azd` registers the location as a source, prompting for a name and confirming first for URLs, then installs from it:

  ```bash
  azd extension install <id> -s https://link/to/registry.json
  ```

  If the same location is already registered, `azd` reuses that source. File paths are stored as absolute paths.

  Under `--no-prompt`, registering a source from a location is not allowed; add the source first with `azd extension source add`.

#### `azd extension uninstall <extension-ids> [flags]`

Removes the requested extensions and, after confirmation, their unused dependency installs. `--no-prompt` accepts dependency removal. Required extensions are blocked unless their dependents are also removed or `--force` is set.

- `--all` Removes all installed extensions when specified.
- `-f, --force` Bypasses dependency protection with a warning.
- `--no-dependencies` Keeps dependency installs.

See [uninstall flow and ownership](./extension-resolution-and-versioning.md#uninstall-flow) for the full rules.

#### `azd extension update <extension-ids>`

> Aliased as `azd extension upgrade` for backward compatibility.

Updates extensions and their installed dependencies to compatible versions. Uses each extension's stored source or the main registry, unless `--source` overrides it. See [source promotion](./extension-resolution-and-versioning.md#update-and-devmain-promotion) and [update results](./extension-resolution-and-versioning.md#update-results) for source selection and failure reporting.

- `--all` Updates all previously installed extensions when specified.
- `-v, --version` Updates a specified extension to an exact version, if provided.
- `-s, --source` Uses a source name or registry URL/file. New locations require interactive registration; existing locations are reused.
- `--no-dependency-updates` Keeps installed dependency versions.
