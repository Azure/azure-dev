# Foundry datasets (Beta)

Register and version Foundry datasets from your terminal.

Until the registry entry lands (see the release checklist at the end), install
from a local build rather than the public registry:

```console
$ azd x pack && azd x publish
$ azd extension install azure.ai.dataset --source local
$ azd ai dataset --help
```

A dataset is a general Foundry asset: evaluation needs one, and so do
fine-tuning and other scenarios. That is why these commands live here rather
than inside `azure.ai.evaluations`.

## Commands

| Command | What it does |
|---|---|
| `azd ai dataset create <name> --from-file <path>` | Register a dataset, publishing its first version |
| `azd ai dataset update <name> --from-file <path>` | Publish a further version |
| `azd ai dataset list` | List the project's datasets, optionally narrowed by `--tag key=value` |
| `azd ai dataset show <name>` | Show one dataset |
| `azd ai dataset download <name>` | Write a version's content to disk |
| `azd ai dataset delete <name>` | Delete a dataset version |
| `azd ai dataset versions list <name>` | List a dataset's versions |

`--version` names the version to publish, on `create` and `update` alike. Omit
it and the next version after the latest registered one is published; a version
the service already holds is refused rather than stepped past, because a version
you named is one you meant.

## Downloading a dataset

Use `azd ai dataset download <name> --version <version> --output-file <path>`
to choose an exact destination for a single-file dataset, including one accessed
through a container SAS. A container-backed download must contain exactly one
file and have `isSingleFile: true` in its dataset metadata to use this option.
A folder dataset, even one holding only one file, requires `--output-dir` instead.
Multi-file datasets always retain every file and its relative path.

Without `--output-file`, downloads land under `--output-dir` (the current
directory by default) as `<name>-<version><extension>` for a single file or
`<name>-<version>/` for a folder. Omit `--version` to download the latest version.
Existing destinations are refused unless `--force` is supplied, including with
`--no-prompt`. `-o json` reports the resolved version, destination path, file count,
and whether the download is a single file.

Overwrite protection also applies to destinations created while a download is
in progress. A cancelled transfer leaves existing content unchanged and removes
its temporary download files, even with `--force`.

## Generating a dataset

Generation is `azd ai eval generate`, in `azure.ai.evaluations`, and stays
there: it writes the `datasets:` entry in `evals/azure.eval.yaml`, which is that
extension's file. Splitting the two would leave a generated dataset registered
with the service but absent from the configuration, so `azd up` would not
reconcile it and no eval could name it.

Once a file exists, `create` registers it here.

Conversation generation produces scenario seeds, not completed transcripts.
Use `azd ai eval init --conversation-mode simulation` to author an evaluation
that turns those seeds into conversations; static mode instead scores completed
messages without invoking an agent. Simulation requires an independent plain
model name or `connection-name/model-deployment` reference. Plain names are passed
unchanged without connection lookup; qualified references validate the project
connection before init writes configuration. See the
[evaluation authoring contract](../azure.ai.evaluations/README.md) for seed
validation, qualified local-binding reuse, connection discovery, and evaluator
selection. Dataset registration does not establish evaluator or model availability.

## Project endpoint

Every command resolves the Foundry project endpoint in this order:

1. `--project-endpoint`
2. `FOUNDRY_PROJECT_ENDPOINT` in the active azd environment, then
   `AZURE_AI_PROJECT_ENDPOINT` there
3. `extensions.ai-projects.context.endpoint` in azd's global config, which
   `azd ai project` writes and this extension only reads. A config that has not
   been migrated yet falls back to `extensions.ai-agents.project.context.endpoint`,
   the key `azure.ai.agents` used before `azd ai project show` moved it.
4. `FOUNDRY_PROJECT_ENDPOINT` in the host environment, then
   `AZURE_AI_PROJECT_ENDPOINT`

Level 3 is worth knowing about: it is machine-wide rather than per-project, so
a project selected with `azd ai project` somewhere else takes precedence over
the variable exported in this shell. `--debug` prints which level answered.

Foundry dataset requests and direct blob transfers do not follow HTTP redirects.

## Debug logging

Request tracing is off by default. `--debug`, or `AZD_EXT_DEBUG=true`, writes it
to a dated log file in the temporary directory rather than the terminal, and
prints that path on stderr.

## Building

```console
$ go build ./...
$ go test ./...
```

## Telemetry

Requires azd 1.37.0 or later and uses the stable v1 telemetry API.

When installed from the official registry, the extension reports the
`dataset.published` usage event once a dataset version has been written. Its
`ext.operation` attribute is exactly one of:

- `create` when the version came from `azd ai dataset create`;
- `update` when it came from `azd ai dataset update`; or
- `unknown` for a write verb this extension does not recognize.

The event is reported after the publish succeeds and before the version is
persisted to the azd environment, which is a convenience step that is allowed
to fail without failing the command.

Event names, attribute keys, and their finite value sets live in
`internal/telemetry/events.go`. Do not call `ReportUsage` directly from command
code, and never include dataset names, versions, tags, file paths, project
endpoints, or anything else a user typed. Failures and their structured error
codes are already reported separately by the extension SDK; this event records
usage only.

## Installation and release prerequisites

Registry installation resolves `azure.ai.dataset` through its entry in
`cli/azd/extensions/registry.json`. A `microsoft.foundry/extension.yaml`
dependency requires that registry entry to resolve. Local installation uses
`azd x pack`, `azd x publish`, and the local extension source.

Release execution requires a registered Azure DevOps pipeline under
`azure-dev/extensions` with access to the shared release infrastructure;
a YAML file alone does not register a pipeline.
The `ext-dataset` issue label routes extension issues.
