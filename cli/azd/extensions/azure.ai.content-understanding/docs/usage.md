# Content Understanding CLI usage guide

This guide covers `azd ai cu` commands, configuration, automation, and local
development. Start with the [README](https://github.com/Azure/azure-dev/blob/main/cli/azd/extensions/azure.ai.content-understanding/README.md) for concepts and first use.
For resource creation, permissions, model deployment, and service defaults, use
the separate [Microsoft Foundry provisioning guide](https://github.com/Azure/azure-dev/blob/main/cli/azd/extensions/azure.ai.content-understanding/docs/provisioning.md).

## Check the installed extension version

Run `azd ai cu version` to display the installed extension version and name.
For scripts, use `azd ai cu version --output json`, which returns
the extension ID as `name` and the installed version as `version`.

## Connect to Microsoft Foundry and check setup

You need a Microsoft Foundry resource endpoint and an identity with access to
Content Understanding, or a resource API key for data-plane commands.
LLM-based prebuilt analyzers and custom analyzers also
require supported language and embeddings model deployments plus Content
Understanding defaults.

Sign in, set the resource endpoint for use without a project, and check
readiness:

```bash
azd auth login
export CU_ENDPOINT="https://<resource-name>.services.ai.azure.com/"
azd ai cu doctor
```

These examples use Bash. In PowerShell, set the endpoint with
`$env:CU_ENDPOINT = "https://<resource-name>.services.ai.azure.com/"`.
Endpoint-only use delegates tenant selection to azd authentication unless you
configure a tenant or subscription. To select a tenant explicitly, set
`AZURE_TENANT_ID` (`export AZURE_TENANT_ID="<tenant-id>"` in Bash or
`$env:AZURE_TENANT_ID = "<tenant-id>"` in PowerShell). An endpoint and tenant ID
do not replace `azd auth login` or supported noninteractive azd authentication
when using Entra ID.

To persist a global CU user default without creating an azd project using
`azd init`:

```bash
azd ai cu config set CU_ENDPOINT "https://<resource-name>.services.ai.azure.com/"
azd ai cu config get CU_ENDPOINT
azd ai cu config list
```

These commands use azd user configuration, not another store. For example,
`azd config set extensions.ai-content-understanding.CU_ENDPOINT <endpoint>`
writes the same setting as the CU shortcut. Both work from any directory without
`azd init`; managing defaults does not require sign-in.

Analysis uses `prebuilt-layout` when no analyzer is specified or configured.
For a resource with the required model deployments and defaults, you can
optionally save a different analyzer and remove that preference later:

```bash
# Use the invoice analyzer by default instead of prebuilt-layout.
azd ai cu config set CU_DEFAULT_ANALYZER prebuilt-invoice
# Remove only the global preference; other configuration sources still apply.
azd ai cu config unset CU_DEFAULT_ANALYZER
```

In an existing azd project, you can instead save project-specific settings in an environment:

```bash
azd env select dev
azd env set CU_ENDPOINT "https://<resource-name>.services.ai.azure.com/"
azd env set AZURE_SUBSCRIPTION_ID "<subscription-id>"
azd env set CU_DEFAULT_ANALYZER prebuilt-layout
azd ai cu doctor --environment dev
```

The selected environment can supply `AZURE_TENANT_ID` directly; otherwise its
resolved subscription is used to look up the user-access tenant.

Use `azd env new dev` if the project does not yet have that environment.
Explicit options and process inputs take precedence over saved settings; clear
process overrides when switching resources.

Microsoft Entra ID through azd is the default authentication method.
Use `azd auth login` or supported noninteractive azd authentication.

For testing or automation, CU data-plane commands also accept a resource API
key from the **process environment only**. Inject `CU_API_KEY` through a CI
secret, or enter it without putting its value in shell history:

```bash
export CU_ENDPOINT="https://<resource-name>.services.ai.azure.com/"
read -r -s -p "CU resource API key: " CU_API_KEY
printf '\n'
export CU_API_KEY
azd ai cu doctor
# Remove the key to return to azd / Entra authentication.
unset CU_API_KEY
```

In PowerShell, inject the secret as `$env:CU_API_KEY`; remove it with
`Remove-Item Env:CU_API_KEY`. Key mode does not request an Entra token or resolve
a tenant. It does not require azd sign-in, but commands still run through the
azd extension host. `doctor` reports the selected authentication method without
printing the key.

An explicitly present empty `CU_API_KEY`, or one containing whitespace or
control characters, is an error, not a request to fall back to Entra ID.
A failed key request does not retry through Entra.

Do not save keys with `azd env set`, `azd config`, or `azd ai cu config`.
Persisted `CU_API_KEY` and API-key configuration entries are rejected, including
empty entries. The CU config shortcut still supports only `CU_ENDPOINT`,
`CU_DEFAULT_ANALYZER`, and `CU_API_VERSION`; there is no `--api-key` flag.
The key is restricted to the configured CU endpoint. Same-resource analyzer
copy without resource selectors works with a key; copy resource discovery
and cross-resource copy require Entra ID. Infrastructure provisioning and
postprovision setup also continue to use Entra ID, not `CU_API_KEY`.

`doctor` shows human-readable checks for configuration, authentication, service
access, and model defaults, with effective `CU_*` settings and their sources.
Use `azd ai cu doctor --output json` for the structured report in scripts and CI;
its `sources` object identifies each setting's source:
`flag: --<name>`, `process`, `azd environment: <name>`, `user config`, or `built-in`.
A readiness warning (`ready: false` in JSON) with missing model requirements can still exit
successfully: non-generative analyzers may remain usable. Authentication,
configuration, and service failures return nonzero. Inspect the report rather
than using the exit code alone as a generative-readiness gate.
For scripts that parse `doctor` output, pass `--output json`.

## Analyze content

Download the public sample invoice and start with `prebuilt-layout`, which does
not require language or embeddings model deployments:

```bash
curl --fail --location --output invoice.pdf \
  https://raw.githubusercontent.com/Azure-Samples/azure-ai-content-understanding-assets/main/document/invoice.pdf

azd ai cu analyze invoice.pdf
```

When no analyzer is specified or configured, analysis defaults to
`prebuilt-layout`. Use `--analyzer` (or `-a`) to override a configured default.

By default, a single analysis displays YAML front matter and Markdown in the
console. `--output default` and `--output markdown` select this same content
format.
The first run also saves `invoice.pdf.result.json`. Use `--reuse` (or `-u`),
equivalent to `--on-existing reuse`, to render original Markdown from that
saved result. Use `--output-file` to write it to a new file:

```bash
azd ai cu analyze \
  --file invoice.pdf \
  --reuse \
  --output markdown \
  --output-file invoice.result.md
```

### Pretty-print results in the terminal

Pretty-printing formats Markdown for terminal reading. It is enabled by
default for a single result printed to stdout. Use `--pretty` (or `-p`) to
enable it explicitly:

```bash
azd ai cu analyze invoice.pdf -u --pretty
```

The preview includes document metadata with `---` delimiters and page comments,
and keeps source line breaks. Reference-style links work across tables.

HTML tables display all columns and switch to labeled cards when they are too wide
for the terminal.

Pretty-printed output uses syntax highlighting when color is enabled. Colors may
change in future versions.

Analysis previews require one resolved input. Pretty also supports JSON, usage,
and dry-run plans; JSON uses indentation and optional syntax coloring rather than
tables.

JSON uses theme-adaptive syntax highlighting. Colors distinguish JSON syntax,
not success or failure; actual shades depend on the terminal color scheme.

Use `--pretty=false` (or `-p=false`) to display original Markdown and HTML tables
without pretty presentation:

```bash
azd ai cu analyze invoice.pdf -u --pretty=false
```

Piping or redirecting stdout disables color, but not pretty presentation.
To save original Markdown and HTML tables through stdout, disable pretty:

```bash
azd ai cu analyze invoice.pdf -u --pretty=false > invoice.raw.md
```

Alternatively, use `--output-file` to save original results directly.
Omit `--pretty` with `--output-file` or `--output-dir`, or when executing a
batch, even if the batch writes beside its inputs. These modes write original
Markdown and HTML tables or complete JSON. Stdout stays empty; stderr shows
blue `SAVED:`, `SUMMARY:`, or `REPORT:` notices naming the written files.
Both `--pretty` and `--pretty=false` are rejected in these modes. A batch
`--dry-run` without either output path is an exception: it accepts `--pretty`
to format the preview. A single terminal result can still use pretty
presentation when the CLI saves its JSON automatically or writes a `--report-file`.

Keep these limitations in mind:

- Unsupported tables, such as those with merged cells or complex headers, display
  an explanatory notice followed by their source HTML.
- Long values can overflow, and some Unicode text or emoji may not align correctly.
  Right-to-left text display depends on your terminal. Markdown tables may shorten
  long links.
- Pretty-printed terminal output removes terminal control characters. Links and
  images are not fetched.
- Piped or redirected previews are uncolored and use an 80-column layout.
  `NO_COLOR` also disables color, not pretty presentation.

### Complete JSON response

For the complete JSON response envelope, including the result, service warnings,
and usage when present, use `--output json`. When the CLI saves the result
JSON, which it does by default, it prints one line naming the saved file to
stderr and does not repeat the JSON on stdout. Open or parse that file instead.
JSON is printed to stdout only with `--no-result-json` and no `--output-file`.

```bash
# Save JSON, reusing a saved result if available; prints only the saved path.
azd ai cu analyze invoice.pdf -u --output json
# Export a saved result without sending a new analysis request.
azd ai cu analyze invoice.pdf --on-existing reuse-only \
  --result-json-file invoice.pdf.result.json \
  --output json --output-file invoice.result.json
```

`-u` analyzes if no saved result is found; `reuse-only` fails instead. In the
export example, `--result-json-file` is the source and `--output-file` is the
destination. To analyze again, use `-f` / `--force`; charges may apply.

`--output json` selects the complete response for saved results,
`--output-file`, and stdout. With the default saved result, stdout is empty.
The view determines the result content, not the filename extension: naming a
file `.json` alone does not change its content.

`--output` selects the result format only; CU notices such as `SAVED:` stay
plain text on stderr. The azd host also reads `-o json`, so it can report a
failure, such as an analyzer mismatch, as a JSON `consoleMessage` object on
stderr. That object is a diagnostic, not an analysis result. Check the exit
code before reading results.

In Markdown mode, `--usage` adds operation-level usage to YAML front matter,
once per analysis result, for both stdout and saved Markdown. It does not add
a document-body section or wrap the Markdown in JSON. Without the flag, Markdown
contains no additional CLI usage metadata. For reused Markdown, `usageNote`
identifies the usage as historical. JSON stdout and `--output-file` with
`--usage` retain the existing `{result, usage}` wrapper; saved result JSON
retains the complete service response, including any service-provided usage
regardless of the flag.
Outcome reports include usage when requested
and present in the service response. V2 reports omit missing or `null` usage
while retaining zero-valued usage objects.

To extract only the first content's Markdown body, without YAML front matter,
install `jq` and read the saved result:

```bash
azd ai cu analyze invoice.pdf -u --output json \
  && jq -r '.result.contents[0].markdown' invoice.pdf.result.json
```

This extracts only the first content, not all segments of a multi-content result.

### Migration from earlier preview versions

`--llm-input` and analyze's `--output none` are removed immediately, without a
deprecation period. Replace `--llm-input=true` with `--output markdown` and
`--llm-input=false` with `--output json`. There is no equivalent CLI replacement
for `none`'s stdout suppression. Use `--pretty=false` when consuming original
stdout content; omit the pretty flag entirely with result-file destinations.
`--no-prompt` does not disable pretty.

### Analyze URLs and batches

For a URL not yet analyzed in this working directory, submit an HTTPS or
Azure Blob SAS URL without downloading it first:

```bash
azd ai cu analyze \
  --url "https://<storage-account>.blob.core.windows.net/<container>/<blob>?<sas-token>" \
  --analyzer prebuilt-layout
```

Analyze a batch while preserving source-relative paths. Start with an unused
`./results` directory:

```bash
azd ai cu analyze \
  --source ./documents \
  --pattern "*.pdf" \
  --recursive \
  --output-dir ./results \
  --result-json-dir ./results \
  --analyzer prebuilt-layout \
  --yes
```

| Argument | Meaning |
| --- | --- |
| `--source ./documents` | Select files from this directory. |
| `--pattern "*.pdf"` | Match source-relative paths using this pattern. Quoting keeps the shell from expanding it. |
| `--recursive` | Include nested directories, excluding hidden directories. |
| `--output-dir ./results` | Save results here, preserving source-relative paths. The default suffix is `.result.md`; use `--output json` for `.result.json`. |
| `--result-json-dir ./results` | Save complete JSON responses under the same directory, preserving source-relative paths. |
| `--analyzer prebuilt-layout` | Explicitly select the analyzer instead of a configured default. |
| `--yes` | Confirm the cost of batches larger than 50 inputs without prompting. |

This batch also writes a [report](#batch-reports) under `./results`.

An invocation with multiple inputs that includes a URL requires `--output-dir`,
even with `--result-json-dir` or `--no-result-json`. For directory input, keep
custom-named reports and result files outside the source tree, or use `--pattern`
to select only your documents. Discovery skips the default report and result
filename patterns, but does not recognize arbitrary output filenames.

Use `--dry-run` without `--yes` to inspect the execution plan before CU calls or
writes. Analysis dry runs still require resolved endpoint and analyzer
configuration. Select inputs using one mode: positional inputs, `--file`,
`--source`, or `--url`. A dry-run status of `reused` predicts reuse without
validating the saved result.

Analysis failures include safe reasons and guidance for the first failed inputs
in discovery order, identified by input number without echoing file paths or URLs.
Long diagnostics are shortened; see the batch report for all per-input outcomes.
Diagnosing a failure does not issue another analysis request.
Missing-resource errors suggest checking the endpoint and available analyzers;
creation conflicts suggest inspecting the existing analyzer and choosing an unused ID.

When `stderr` is an interactive terminal, analysis shows a gray
`Analyzing <target>...` spinner (`NO_COLOR` disables color). Concurrent inputs
share one status line that cycles through active targets. Local targets show
the file name; URL targets omit credentials, query parameters, and fragments.
The status clears before results or errors appear. It is omitted when `stderr`
is redirected, in JSON or debug mode, and during dry runs. Redirecting `stdout`
alone does not suppress it. It is never saved in result or report files.

- Batch concurrency defaults to 4; `--concurrency` accepts 1-32.
- More than 50 selected inputs require confirmation or explicit `--yes`.

### Save and reuse analysis results

- Analysis saves the complete service response as `<input>.result.json` by
  default, even when Markdown is printed. For URLs the default directory is
  `./cu-results/`. Use `--result-json-file` for an exact single-input path,
  `--result-json-dir` for a directory, or `--no-result-json` to opt out. JSON
  written to an explicit output destination also serves as the saved result
  unless you set a separate result destination. For a local file discovered
  under `--source`, `--result-json-dir` preserves its path relative to the
  source directory. Direct inputs with the same filename can share a result path
  in a common `--result-json-dir`; use `--source` or separate result
  directories to avoid collisions.
  To render Markdown from a compatible local result previously written with
  `--output-dir`, use `-u` and pass the old output directory as `--result-json-dir`.
  Previously saved URL results without an index entry aren't eligible for reuse.
- Concurrent runs for local inputs or URLs with an explicit result filename
  share a lock when they target the same result file on the same machine
  and use the same user configuration. After waiting, the CLI checks the
  existing-result policy again. `--force` still requests a new analysis.
- `--no-result-json` also bypasses saved-result lookup and the URL index.
  It cannot be combined with `reuse-only`, `--result-json-file`, or
  `--result-json-dir`. For URL inputs, a generated filename under
  `--output-dir` must fit in 240 UTF-8 bytes; use `--output-file` for one input
  if it does not. A requested `--output json --output-file` is still written.
- With the default `error` policy, an existing saved result or requested
  output fails the input without analyzing it. Use `-u` to reuse a saved
  result or `-f` to analyze again. To change the default, see the `CU_ON_EXISTS`
  policies in `azd ai cu env-var --help`.
- Use `-u` / `--reuse` (equivalent to `--on-existing reuse`) to render from a
  matching saved result or analyze on a miss. An existing separate output
  skips the input without writing result JSON. To create a missing result,
  choose a different output destination.
- Use `--on-existing reuse-only` to require a saved result: a missing result
  fails instead of being analyzed.
- `--on-existing skip` was removed; use `reuse` instead.
- The saved result must contain an `analyzerId` that matches the selected
  analyzer and an `apiVersion` that matches the selected API version
  (`--api-version`, `CU_API_VERSION`, or the default). The result filename does
  not include the API version. For local inputs, reuse rejects results older
  than the source file. An invalid, stale, or mismatched result, including one
  without an `apiVersion`, fails under either reuse policy without sending an
  analysis request. Use `-f` / `--force` (equivalent to
  `--on-existing reanalyze`) to analyze again and replace the saved result
  after success. This may incur charges; it does not control service-side
  caching. Use only one policy selector.

```bash
# Save Markdown and complete JSON beside two inputs without saved results.
azd ai cu analyze first.pdf second.pdf

# Render Markdown from the saved JSON into a new directory.
azd ai cu analyze first.pdf second.pdf -u --output-dir ./rendered
```

### Reuse URL results

URL inputs follow the same policies as local files, whether selected with a
flag or through `CU_ON_EXISTS`. The CLI keeps a local index under
`./cu-results/`; rerun from the same working directory and
select the same result destination. For example, after running the Azure Blob
example above, pass the same URL with `-u` to render the saved result:

```bash
azd ai cu analyze \
  --url "https://<storage-account>.blob.core.windows.net/<container>/<blob>?<sas-token>" \
  --analyzer prebuilt-layout -u
```

Standard Azure Blob result paths mirror the account, container, and blob path
without SAS parameters; `versionid` and `snapshot` distinguish results. Other
URLs use host/path filenames with numeric suffixes for collisions. Their query
parameters can distinguish results but do not appear in filenames. Hostname
casing and an explicit `:443` do not distinguish generic HTTPS URLs; paths and
query parameters still do. Recognized
Azure Blob SAS authorization parameters and URL fragments do not distinguish
results. For derived paths, a separate `--output-dir` uses the saved JSON's
relative Blob path or allocated basename. Exact
`--result-json-file` and `--output-file` paths are never renumbered; with an
exact result file, generated output uses the sanitized URL basename.
The index does not store full URLs, but filenames can reveal host and path
information. Reuse doesn't check whether the URL's contents have changed.
The CLI rejects duplicate URL identities in the same result destination.
URLs with embedded user information are rejected.

- Use the original destination spelling. On Windows, case-only differences can
  match if they resolve to the same entry. Windows 8.3 short names, macOS case
  variants, and different hard links don't match for reuse. An occupied exact
  or Azure Blob result path cannot be replaced through an 8.3 or macOS case
  alias, even with `--force`. For generic URLs, a directory alias can instead
  select a different scope and cause `--force` to allocate a new result.
- Keep the index (`./cu-results/.cu-url-index.json`) in the working directory
  and its key in azd's private user-config directory. If either is missing,
  restore the matching pair for the original working directory or start in
  a new working directory. If you used a custom result directory, choose a
  new empty one for the fresh scope. Removing both loses the mappings;
  existing files aren't automatically indexed.
  If saving succeeded but updating the index failed, retry with `-u` or
  `--on-existing reuse-only`. Recovery
  succeeds only if the CLI can verify that the saved file matches the index.
- Before using `--force`, check your output paths. It can replace an
  unverifiable file at a reserved result path after successful analysis, with a
  warning. It can replace a separate generated output only if the URL already
  has a completed index entry. Otherwise move the existing output or, for a
  single input, choose an unused `--output-file`.

### Batch reports

Batch runs write a `cu-analyze-report-<timestamp>.json` file by default.
The CLI places it in `--output-dir` if set, otherwise in `--result-json-dir`
if set, and otherwise in the working directory. Use `--report-file` to specify
another path or to request a report for one input. Reports are never overwritten.

When a single input is skipped, the CLI prints a `SKIPPED:` notice on stderr
and leaves stdout empty. Use `--report-file` to capture the `skipped` status
in a script.

Reports use `cu-cli/analyze-report/v2`. To migrate a script from v1, handle both
`analyzed` and `reused` where it previously expected `succeeded`. For a total
success count, use `counts.analyzed + counts.reused`. The `failed` and
`skipped` statuses and counts remain. Each entry includes `result_json_path`
and `output`, which can be `null` when the path does not apply. For a skipped
input, `result_json_path` can be a planned path, not an existing file.

In reports, resolve relative paths against the
working directory where you ran `azd ai cu analyze`, not the directory
containing the report. Some paths are absolute, such as saved JSON paths for
URL inputs and default JSON paths next to local inputs.

Analyze no longer prints a JSON execution summary on stdout. If your script
read per-input statuses or usage from stdout, read the report instead: batches
write one by default, and `--report-file` requests one for a single input.

An input with an unusable result or output path can fail without blocking the
other inputs. The report identifies the affected path and, for filesystem
errors, the `save-result-json` or `write-output` stage. A batch with failed
inputs returns a nonzero exit code even if the report is saved. If the report path
itself is unusable, the CLI stops before analysis when it can detect the problem
in advance. If the report write fails later, the command returns a nonzero exit
code and keeps any results already written.

## Create a custom analyzer

Custom analyzers require supported model deployments and configured Content
Understanding defaults. Inspect the current resource mappings first:

```bash
# Read the resource's model-to-deployment defaults without changing them.
azd ai cu defaults show
```

Generate a starter schema from the sample invoice:

```bash
# --name sets the analyzer ID; --from-sample asks the service to suggest fields.
# --output-file saves the suggested definition for review and editing.
azd ai cu analyzer schema create \
  --name invoice_v1 \
  --from-sample invoice.pdf \
  --output-file invoice-schema.json
```

Schema suggestion calls the service and can incur charges. For an offline
starter instead, replace `--from-sample invoice.pdf` with `--from-template`.
Template mode also supports `--modality document|image|audio|video` and
`--type extraction|classification`.

Review and edit the generated fields, descriptions, and model mappings, then
validate the definition locally:

```bash
# --schema selects the local definition; --spec adds bundled service-contract checks.
# --strict treats authoring warnings as validation failures.
azd ai cu analyzer validate \
  --schema invoice-schema.json \
  --spec \
  --strict
```

Validation is offline and does not require an azd project, endpoint, or sign-in.
Errors in valid JSON identify the property by its one-based source line and column,
without displaying authored field names or rejected values. Columns count Unicode
characters; tabs count as one character. Missing properties point to their
containing object when available. Ambiguous dotted paths list all matching source
locations.

Create a new analyzer from the reviewed definition:

```bash
# --name sets the new analyzer ID; --schema supplies its definition.
azd ai cu analyzer create \
  --name invoice_v1 \
  --schema invoice-schema.json
```

Custom analyzer IDs use 1-64 ASCII letters, numbers, or underscores, such as
`invoice_v1`. Create never replaces an existing analyzer.

Test the analyzer against a local sample:

```bash
# --name selects the analyzer; --file supplies the local document.
# --output-file saves the report; --yes confirms billed batches larger than 50 samples.
azd ai cu analyzer test \
  --name invoice_v1 \
  --file invoice.pdf \
  --output-file test-report.json \
  --yes
```

An analyzer test sends local samples to the service and reports
field population and confidence, not extraction accuracy. Its concurrency
defaults to 4 and accepts 1-16. Its `--dry-run` mode is fully offline.

## Manage analyzers and defaults

List custom analyzers ordered by creation time:

```bash
# --kind custom excludes service-provided analyzers; --sort-by chooses the ordering field.
azd ai cu analyzer list --kind custom --sort-by createdAt
```

Inspect an analyzer definition:

```bash
# invoice_v1 identifies the analyzer to inspect.
azd ai cu analyzer show invoice_v1
```

Copy an existing custom analyzer to a new ID:

```bash
# Copy the definition from invoice_v1 to a new analyzer named invoice_v2.
azd ai cu analyzer copy invoice_v1 invoice_v2
```

Without resource selectors, copy stays on the configured resource.
Cross-resource copy accepts `--source-resource` and `--destination-resource`
as account names, ARM resource IDs, or HTTPS endpoints. Use the corresponding
subscription and resource-group flags to narrow discovery. Missing custom
analyzer dependencies must be copied explicitly. Copy never replaces an
existing destination.

Delete the copied analyzer when it is no longer needed:

```bash
# invoice_v2 identifies the analyzer to delete; --yes confirms deletion without prompting.
azd ai cu analyzer delete invoice_v2 --yes
```

Without `--yes`, deletion requires interactive confirmation.

Inspect the resource's current model-to-deployment defaults:

```bash
# Read service defaults without changing them.
azd ai cu defaults show
```

Apply mappings from the selected azd environment:

```bash
# --from-environment loads cu.modelDeployments from the selected azd environment.
azd ai cu defaults set --from-environment
```

Defaults are model-to-deployment settings on the CU resource, not local CLI
settings. `--from-environment` uses `cu.modelDeployments`; repeatable
`--model MODEL=DEPLOYMENT` arguments override those mappings. Updates merge
with existing service mappings unless `--replace` skips the client-side merge.
The service still uses merge-patch semantics, so omitted mappings are not
guaranteed to be deleted.

`doctor --fix-defaults` explicitly updates defaults from environment model
mappings. It does not deploy models or provision resources.

## Configuration and API versions

The default API version is `2025-11-01`. `--api-version` also accepts
`2026-06-01-preview` and any valid calendar date in `YYYY-MM-DD-preview` format.
The service determines whether the requested preview version is available and
supports the operation. Other GA versions, malformed dates, and extra suffixes
are rejected.

Inline analysis requires a preview version and does not fall back to
asynchronous analysis. This example submits a new request that may incur
charges. Use an unused result file so the earlier async result does not affect
this run:

```bash
azd ai cu analyze \
  --file invoice.pdf \
  --analyzer prebuilt-layout \
  --result-json-file invoice.inline.result.json \
  --inline \
  --api-version 2026-06-01-preview
```

By default the CLI saves the successful inline response unchanged. If its result lacks
`analyzerId`, the CLI can present it on the original run but cannot verify the
analyzer on a later `-u` run. Reuse then fails without producing new output or
sending another analysis request.

Offline authoring checks accept the same preview versions, but `analyzer validate
--spec` requires a bundled contract. Contracts are available only for
`2025-11-01` and `2026-06-01-preview`. For other preview versions, omit `--spec`;
the CLI reports a clear error rather than silently substituting a contract.

Successful inline responses can omit detected MIME metadata. Full JSON output
preserves that response as returned; the readable LLM-input view uses
`mimeType: unknown` when the service supplies no MIME type. Inline success does
not trigger asynchronous polling or fallback.

Endpoint, default analyzer, and API version use the exact, case-sensitive names
`CU_ENDPOINT`, `CU_DEFAULT_ANALYZER`, and `CU_API_VERSION` across process
variables, azd environment values, and CU user defaults. There are no alternate
setting names or compatibility fallbacks: `FOUNDRY_ENDPOINT`,
`cu.defaultAnalyzer`, and `cu.apiVersion` are not read as substitutes.

Service commands use one shared resolver, in this order:

1. Explicit command flags.
2. Process environment variables.
3. Applicable azd project-environment values.
4. CU user defaults under `extensions.ai-content-understanding` in azd user configuration.
5. Built-in defaults, or an actionable missing-setting error.

| Setting | Highest to lowest priority |
| --- | --- |
| Endpoint | `--endpoint`; process `CU_ENDPOINT`; applicable environment `CU_ENDPOINT`; user default `CU_ENDPOINT`; missing-setting error. |
| API version | `--api-version`; process `CU_API_VERSION`; applicable environment `CU_API_VERSION`; user default `CU_API_VERSION`; `2025-11-01`. |
| Default analyzer | `--analyzer`; process `CU_DEFAULT_ANALYZER`; applicable environment `CU_DEFAULT_ANALYZER`; user default `CU_DEFAULT_ANALYZER`; `prebuilt-layout`. |
| Model mappings | Explicit mappings; environment config `cu.modelDeployments`; empty mapping. |
| Tenant | Process `AZURE_TENANT_ID`; selected environment `AZURE_TENANT_ID`; default deployment context for the default environment, or resolved subscription lookup for explicitly selected environments and endpoint-only use. Endpoint-only use without a tenant or subscription delegates to azd authentication. |
| Subscription/resource group | Explicit resource selectors; process `AZURE_SUBSCRIPTION_ID` / `AZURE_RESOURCE_GROUP`; selected environment values; default deployment scope when applicable. |

With no explicit `--environment` or process `AZD_ENVIRONMENT`, a process or command-line
endpoint selects endpoint-only mode: project-environment settings are not loaded,
even inside a project. User defaults can still supply the analyzer and API version.
Otherwise the current project environment is used when available. If there is
no project or no current environment, user defaults allow the command to run without one.
An explicitly selected missing environment always fails; it never silently
falls back to user defaults. Other environment-loading failures also fail.
Explicitly selected environments do not borrow tenant or scope from an unrelated environment.

Invalid effective values fail instead of falling back to a lower-priority source.
Public-cloud resource endpoints must use HTTPS with a resource hostname under
`services.ai.azure.com` or `cognitiveservices.azure.com`, on the default port or
explicit port `443`. Arbitrary hosts, IP addresses, and other ports are rejected
before service authentication to prevent sending credentials to an untrusted server.
This applies to endpoints supplied through flags, process variables, azd environments,
user defaults, and Azure resource discovery.
Explicitly empty command flags are rejected. Empty process or azd environment
values are generally treated as unset, but an empty `CU_ON_EXISTS` is rejected
if it is the selected policy setting. An explicitly empty process `CU_API_KEY`
is also rejected. `config set` rejects empty values; use `config unset` to remove
a user default.

`config get` and `config list` show only stored CU user defaults, not merged
effective settings. Unsupported setting names are rejected by the shortcut.
`config unset` removes only the user default; it does not change shell variables
or an azd environment. These commands do not accept `--environment`.
Direct `azd config` writes are validated when their values are used.
Use `doctor` for effective values and sources. These CLI preferences are separate
from resource-level model defaults managed by `azd ai cu defaults`.

Offline schema templates and validation remain independent of resource settings
and user defaults; they use their existing explicit/API-version process inputs.

The following tenant rules apply to Entra ID, not API-key authentication.
When tenant selection is delegated to azd, `azd auth token` uses its normal
resolution: the current project's subscription, process `AZURE_SUBSCRIPTION_ID`,
then the signed-in identity's home tenant. Being inside a project can therefore
affect authentication even though the extension does not load project settings
for endpoint-only operation.

| Scenario | Tenant behavior |
|---|---|
| Default project environment with a tenant or deployment context | Uses the configured tenant, or the default deployment context. |
| Explicitly selected environment with a configured tenant | Uses that tenant; process `AZURE_TENANT_ID` takes precedence over saved values. |
| Explicitly selected environment without a tenant | Looks up the user-access tenant for the resolved subscription. If neither can be resolved, reports an error instead of using another environment. |
| Endpoint without an environment selection, with a configured tenant | Uses the configured tenant. |
| Endpoint without an environment selection, no configured tenant | Looks up the resolved subscription if present; otherwise delegates tenant selection to azd authentication. |
| No valid azd authentication, even with endpoint and tenant | Authentication is still required; sign in through azd. |
| Help or version | No authentication or tenant configuration is required. |

For guest or cross-tenant access, the signed-in identity must have access through
the appropriate tenant. A tenant ID does not grant resource permissions, and the
extension does not infer a tenant from the endpoint.

### Environment-variable reference

Use `azd ai cu env-var` or `azd ai cu env-var --help` to list **all** supported
process variables, including unset variables, with descriptions, accepted
values, defaults, scopes, and precedence. This help is offline and never reads
or prints credential values.

Use `azd ai cu env-var list` to inspect currently set supported process inputs with sensitive
values redacted. It does not dump saved azd environment settings or unrelated
variables. When no policy flag is passed, the CLI checks process `CU_ON_EXISTS`,
the selected azd environment (`azd env set CU_ON_EXISTS reuse-only`), and user defaults
(`azd ai cu config set CU_ON_EXISTS reuse`), in that order. A configured policy
applies to local and URL inputs. Legacy `FOUNDRY_ENDPOINT` values are not an alias for
`CU_ENDPOINT` in service-command configuration. Infrastructure choices are
generated from flags into Bicep parameters and azd environment config; see
[provisioning settings](provisioning.md#generated-post-provision-behavior).
The equivalent direct azd user-config command is
`azd config set extensions.ai-content-understanding.CU_ON_EXISTS reuse`.

The table below covers CU runtime settings and shared azd context inputs.
Provisioning state and controls are documented separately as
[deployment outputs](provisioning.md#deployment-outputs),
the [postprovision-only override](provisioning.md#postprovision-only-override),
and [compatibility inputs](provisioning.md#compatibility-with-existing-generated-projects).
`_CU_PROVISIONED_*` values are saved deployment metadata, not runtime process
inputs. Postprovision setup writes the runtime `CU_ENDPOINT` separately;
`_CU_PROVISIONED_ENDPOINT` is not an alias for it. Saved provisioned subscription
and resource-group values supply scope hints without overriding explicit flags
or process scope inputs.

| Variable | Purpose and default |
| --- | --- |
| `CU_ENDPOINT` | CU HTTPS resource endpoint; required unless supplied by another configuration source. |
| `CU_API_VERSION` | Service API version; defaults to `2025-11-01`. |
| `CU_DEFAULT_ANALYZER` | Analysis default; `prebuilt-layout` when no override is configured. |
| `CU_API_KEY` | Optional process-only resource key for CU data-plane requests; unset means Entra ID. Always redacted. |
| `CU_ON_EXISTS` | Existing-result policy: `error` (default), `reuse`, `reuse-only`, or `reanalyze`. Explicit policy flags take precedence. |
| `AZD_ENVIRONMENT` | Project-environment selection; `--environment` takes precedence. |
| `AZURE_TENANT_ID` | Entra user-access tenant; not looked up in API-key mode. |
| `AZURE_SUBSCRIPTION_ID` | Azure resource scope and Entra tenant lookup. |
| `AZURE_RESOURCE_GROUP` | Azure resource scope for discovery. |

The azd extension SDK also reads these inherited process inputs. Corresponding
explicit flags take precedence over the SDK environment defaults:

| Variable | Purpose | Default when unset |
| --- | --- | --- |
| `AZD_DEBUG` | Enables debug and diagnostics logging; use `true` or `false`. Corresponds to `--debug`. | `false` |
| `AZD_NO_PROMPT` | Disables interactive prompts; use `true` or `false`. Corresponds to `--no-prompt` and does not imply `--yes`. | `false` |
| `AZD_CWD` | Sets the working directory for command execution. Corresponds to `--cwd` / `-C`. | Inherits the process working directory. |

## Command overview

| Command | Purpose |
| --- | --- |
| `azd ai cu analyze` | Analyze local files, directories, or HTTPS URLs. |
| `azd ai cu analyzer` | List, show, create, copy, delete, validate, and test analyzers. |
| `azd ai cu analyzer schema create` | Generate an offline starter or suggest fields from a sample. |
| `azd ai cu defaults` | Read or configure model-to-deployment defaults. |
| `azd ai cu config` | Set, get, list, or unset CU user defaults in azd configuration. |
| `azd ai cu infra generate` | Generate an azd/Bicep project and its postprovision hooks. |
| `azd ai cu doctor` | Show readable connectivity and readiness checks; use `--output json` for automation. |
| `azd ai cu env-var list` | Inspect supported process inputs with secrets redacted. |
| `azd ai cu version` | Show the installed extension version. |

Run `azd ai cu <command> --help` for command-specific options and common-use
examples with descriptions. Help uses azd-style headings and colors when enabled;
set `NO_COLOR=1` for plain text.
CU writes its warnings, routine notices, and infrastructure prompt guidance to
stderr, separate from results on stdout. Yellow labels mark
non-fatal warnings, including prompt input you can correct. Blue `REUSED:`
`SKIPPED:`, `SAVED:`, `SUMMARY:`, and `REPORT:` labels, matching azd's
`Suggestion:` label, mark routine analysis outcomes. Diagnostic paths are quoted to make common file paths
easier to copy into PowerShell, bash, or zsh. The gray analysis spinner
appears only on interactive stderr, outside JSON and debug modes. Redirect
stderr to disable it without affecting result output.

In text mode, azd prints command errors to stdout. When stdout is redirected
to a different destination than stderr, such as `> out.md`, CU also writes the
`ERROR:` and `Suggestion:` lines to stderr so they remain visible. The
redirected file still receives azd's copy of the error. With `--output json`,
azd 1.40.0 or later already writes errors to stderr, so CU does not repeat them.

Follow-up actions in infrastructure generation and doctor reports use
azd's blue highlight; infrastructure inline comments use gray. Explicit JSON
and `none` modes leave CU diagnostics uncolored. Command failures exit
nonzero, and azd displays the error and any suggestions.

## Usage guidance

- Analyze supports `default`, `markdown`, and `json`; default and markdown
  select YAML front matter and Markdown, with pretty presentation enabled.
  Other commands retain their existing `default`, `json`, and `none` options.
  `doctor` defaults to readable diagnostics, and
  `infra generate` defaults to a readable project summary.
  Other commands, dry runs, and
  JSON-mode `--usage` wrappers use JSON. Use `--output json` for complete analysis JSON.
- For commands other than analyze, `--output none` suppresses successful stdout, not service operations, requested
  file writes, confirmations, or errors. Always check the exit code before parsing
  output: the azd host can render extension errors on stdout.
- `--no-prompt` disables interactive confirmation; it does not imply `--yes`.
  For unattended infrastructure generation, pass `--subscription "<name-or-id>"`
  to select an accessible subscription without changing azd defaults.
  IDs and names match case-insensitively; duplicate names require an ID.
  An explicit selection overrides defaults and never falls back to another
  subscription. Without it, provide an unambiguous azd default subscription.
  Also set `--models none`, `recommended`, or explicit
  comma-separated `model@version` selectors.
- Write extracted content only to trusted private directories. Output safety
  checks reject symlinks, unsafe shared directories, and unsupported filesystems
  without changing existing permissions. Network output volumes are not supported.
- Diagnostics redact sensitive details, but intentional result stdout and saved
  files can contain document content. Do not share credentials, SAS URLs, or
  extracted customer data in logs, issues, or source control.

## Local development

To build from source, use the Go version declared in [go.mod](../go.mod) and
install the azd extension developer kit. From the azure-dev repository root:

```bash
azd ext install microsoft.azd.extensions
cd cli/azd/extensions/azure.ai.content-understanding
azd x build
azd x pack
azd x publish
azd ext install azure.ai.content-understanding --source local
azd ai cu --help
```

`azd x publish` without a GitHub repository publishes to the local extension
registry, not the public registry. Subsequent `azd x build` or `azd x watch`
runs rebuild and reinstall the extension without repeating the initial
packaging and registration steps.

Tests live
beside their Go packages under [internal/](../internal/), including command,
REST-client adapter, generated-project, and recorded-playback tests:

```bash
go test -race ./... -count=1
go fix ./...
golangci-lint run ./...

cd cu-rest-client
go test -race ./... -count=1
go fix ./...
golangci-lint run ./...
cd ..

cspell lint '**/*.go' '**/*.md' --config ./cspell.yaml --no-progress
```

The extension uses a [Content Understanding client](https://github.com/Azure/azure-dev/blob/main/cli/azd/extensions/azure.ai.content-understanding/cu-rest-client/README.md)
maintained for this extension. It is an extension-internal dependency, not a
separately published package.
CI tests and lints both modules. Ordinary tests use fakes, local
servers, and strict recordings; they do not call Azure.
Reused assets retain their [fixture provenance](../testdata/parity/fixtures.yaml).
Extension-local LF rules keep byte-level fixture and embedded-asset hashes stable
across platforms.

[ci-test.ps1](../ci-test.ps1) is the shared release pipeline's test entry point.
Its Windows and Mac jobs also run [ci-smoke.ps1](../ci-smoke.ps1), which verifies
an official azd 1.37.0 archive and exercises local-registry installation, help,
version, offline validation, and cleanup against the built extension binary.
Generated-project tests execute the Bash and PowerShell launchers; PowerShell
is required on Windows and is tested elsewhere when `pwsh` is available.
Offline tests do not establish live authentication/RBAC, deployment success,
or release signing and publication.

## More information

- [Getting started](https://github.com/Azure/azure-dev/blob/main/cli/azd/extensions/azure.ai.content-understanding/README.md)
- [Microsoft Foundry provisioning](https://github.com/Azure/azure-dev/blob/main/cli/azd/extensions/azure.ai.content-understanding/docs/provisioning.md)
- [Release history](https://github.com/Azure/azure-dev/blob/main/cli/azd/extensions/azure.ai.content-understanding/CHANGELOG.md)
- [Azure Content Understanding documentation](https://learn.microsoft.com/azure/ai-services/content-understanding/)
- [Prebuilt analyzers](https://learn.microsoft.com/azure/ai-services/content-understanding/concepts/prebuilt-analyzers)
- [Azure Developer CLI documentation](https://learn.microsoft.com/azure/developer/azure-developer-cli/)
- [Extension development guidelines](https://github.com/Azure/azure-dev/blob/main/cli/azd/docs/extensions/extensions-style-guide.md)
