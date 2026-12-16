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

In a directory without a saved result for this sample, download the public
invoice and analyze it with `prebuilt-layout`, which does not require language
or embeddings model deployments. The examples select the analyzer and policy
explicitly so configured defaults do not change the sequence:

```bash
curl --fail --location --output invoice.pdf \
  https://raw.githubusercontent.com/Azure-Samples/azure-ai-content-understanding-assets/main/document/invoice.pdf

azd ai cu analyze invoice.pdf -a prebuilt-layout --on-existing error
```

When no analyzer is specified or configured, analysis defaults to
`prebuilt-layout`. Use `--analyzer` (or `-a`) to override a configured default.

By default, a single analysis displays YAML front matter and Markdown in the
console with pretty presentation. `--output default` and `--output markdown`
select this same content format.
The first run also saves `invoice.pdf.result.json`. Render original Markdown
from that saved result with `-u` and write it to a new file with `--output-file`:

```bash
azd ai cu analyze \
  --file invoice.pdf \
  --analyzer prebuilt-layout \
  -u \
  --output markdown \
  --output-file invoice.result.md
```

### Pretty-print results in the terminal

Pretty presentation is enabled by default for a single terminal result.
Use `--pretty` (or `-p`) to enable it explicitly:

```bash
azd ai cu analyze invoice.pdf -a prebuilt-layout -u --pretty
```

Omitting `--pretty` produces the same presentation.

Pretty-printing formats Markdown for terminal reading. The preview includes
document metadata with `---` delimiters and page comments, and keeps source line
breaks. Reference-style links work across tables.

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
azd ai cu analyze invoice.pdf -a prebuilt-layout -u --pretty=false
```

Piping or redirecting stdout disables color, but not pretty presentation.
To save original Markdown and HTML tables through stdout, disable pretty:

```bash
azd ai cu analyze invoice.pdf -a prebuilt-layout -u --pretty=false > invoice.raw.md
```

Alternatively, use `--output-file` to save original results directly.
When saving results, including local batches without an output directory, pretty
is automatically disabled when omitted, and the terminal prints the existing JSON
execution summary. Saved results retain original Markdown and HTML tables, or the
complete response for `--output json`; pretty affects only terminal presentation.
Do not explicitly specify `--pretty` in result-file mode, even as `--pretty=false`:
both true and false are rejected. `--report-file` remains compatible with terminal
previews.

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
and usage when present, use `--output json`. These examples reuse the saved
sidecar from the initial analysis, first displaying it and then copying it:

```bash
# Display the complete response as JSON.
azd ai cu analyze invoice.pdf -a prebuilt-layout -u --output json
# Select the saved sidecar explicitly when copying it to a different file.
azd ai cu analyze invoice.pdf -a prebuilt-layout -u --result-json-file invoice.pdf.result.json \
  --output json --output-file invoice.result.json
```

`-u` does not analyze if the saved result is missing or invalid. To send a
new analysis request instead, use `-f` / `--force`; charges may apply.

`--output json` selects the complete response for both console and saved results.
The view determines the result content, not the filename extension: naming a
file `.json` alone does not change its content.
In Markdown mode, `--usage` adds operation-level usage to YAML front matter,
once per analysis result, for both stdout and saved Markdown. It does not add
a document-body section or wrap the Markdown in JSON. Without the flag, Markdown
contains no additional CLI usage metadata. JSON stdout with `--usage` retains
the existing `{result, usage}` wrapper; saved JSON retains the complete service
response, including any service-provided usage regardless of the flag.
Execution summaries and requested outcome reports include usage when requested
and present in the service response. V2 reports omit missing or `null` usage
while retaining zero-valued usage objects.

To extract only the first content's Markdown body, without YAML front matter,
install `jq` and use:

```bash
azd ai cu analyze invoice.pdf -a prebuilt-layout -u --output json --pretty=false \
  | jq -r '.result.contents[0].markdown'
```

This extracts only the first content, not all segments of a multi-content result.

### Migration from earlier preview versions

`--llm-input` and analyze's `--output none` are removed immediately, without a
deprecation period. Replace `--llm-input=true` with `--output markdown` and
`--llm-input=false` with `--output json`. There is no equivalent CLI replacement
for `none`'s stdout suppression. Use `--pretty=false` when consuming original
stdout content; omit the pretty flag entirely with result-file destinations.
`--no-prompt` does not disable pretty.

Local batches without an output directory continue to save original results beside
their inputs, with pretty automatically disabled. Omit the pretty flag when saving
batch results, whether beside the inputs or under `--output-dir`.

For a URL not yet analyzed in this working directory, submit an HTTPS or
Azure Blob SAS URL without downloading it first:

```bash
azd ai cu analyze \
  --url "https://<storage-account>.blob.core.windows.net/<container>/<blob>?<sas-token>" \
  --analyzer prebuilt-layout \
  --on-existing error
```

Analyze a batch while preserving source-relative paths. Start with an unused
`./results` directory and `./report.json` path:

```bash
azd ai cu analyze \
  --source ./documents \
  --pattern "*.pdf" \
  --recursive \
  --output-dir ./results \
  --result-json-dir ./results \
  --report-file ./report.json \
  --analyzer prebuilt-layout \
  --on-existing error \
  --yes
```

| Argument | Meaning |
| --- | --- |
| `--source ./documents` | Select files from this directory. |
| `--pattern "*.pdf"` | Match source-relative paths using this pattern. Quoting keeps the shell from expanding it. |
| `--recursive` | Include nested directories, excluding hidden directories. |
| `--output-dir ./results` | Save results here, preserving source-relative paths. The default suffix is `.result.md`; use `--output json` for `.result.json`. |
| `--report-file ./report.json` | Write a new JSON report of per-input outcomes, separate from extracted results. |
| `--analyzer prebuilt-layout` | Explicitly select the analyzer instead of a configured default. |
| `--yes` | Confirm the cost of batches larger than 50 inputs without prompting. |

Use `--dry-run` without `--yes` to inspect the execution plan before CU calls or
writes. Analysis dry runs still require resolved endpoint and analyzer
configuration. Select inputs using one mode: positional inputs, `--file`,
`--source`, or `--url`.

Analysis failures include safe reasons and guidance for the first failed inputs
in discovery order, identified by input number without echoing file paths or URLs.
Long diagnostics are shortened; use `--report-file` on the original run to retain
all per-input outcomes. Diagnosing a failure does not issue another analysis request.
Missing-resource errors suggest checking the endpoint and available analyzers;
creation conflicts suggest inspecting the existing analyzer and choosing an unused ID.

In an interactive terminal, analysis shows an animated `Analyzing <target>...`
status in the action color (`NO_COLOR` disables color). Concurrent inputs share
one status line that cycles through active targets. Local targets show the file
name; URL targets omit credentials, query parameters, and fragments. The status
clears before results or errors appear and is omitted for redirected or piped
stdout, JSON output, and dry runs. It is never saved in result or report files.

- Batch concurrency defaults to 4; `--concurrency` accepts 1-32.
- More than 50 selected inputs require confirmation or explicit `--yes`.
- Analysis saves the complete service response as `<input>.result.json` by
  default, even when Markdown is printed. For URLs the default directory is
  `./cu-results/`. Use `--result-json-file` for an exact single-input path,
  `--result-json-dir` for a directory, or `--no-result-json` to opt out. JSON
  written to an explicit output destination also serves as the saved result
  unless you set a separate result destination. For a local file discovered
  under `--source`, `--result-json-dir` preserves its path relative to the
  source directory; a directly specified file uses only its filename.
  To render Markdown from JSON previously written with `--output-dir`, use
  `-u` and pass the old output directory as `--result-json-dir`.
- `--no-result-json` also bypasses saved-result lookup and the URL index.
  It cannot be combined with `reuse`, `--result-json-file`, or
  `--result-json-dir`. For URL inputs, a generated filename under
  `--output-dir` must fit in 240 UTF-8 bytes; use `--output-file` for one input
  if it does not. A requested `--output json --output-file` is still written.
- With the default policy, an existing result JSON alone skips the input with
  a warning; a conflicting requested output fails it. With
  `--on-existing skip`, an existing output skips the input. If only a local
  result JSON exists, `skip` validates it and renders the missing output without
  another analysis. It does not read saved URL results. If a separate URL
  output already exists, the skip notice names that file and the planned
  result JSON path without implying that the result exists or suggesting reuse.
- Use `-u` / `--reuse` or `--on-existing reuse` to render from a matching saved result.
  The saved result must contain an `analyzerId` that matches the selected analyzer.
  A miss, outdated local result, invalid JSON, or missing or mismatched analyzer ID
  fails without sending an analysis request. Use `-f` / `--force` (equivalent to
  `--on-existing reanalyze`) to analyze again and replace the saved result
  after success. This may incur charges; it does not control service-side
  caching. Use only one policy selector.

For URL inputs, reuse must be selected on the command line. The CLI keeps a
local index under `./cu-results/`; rerun from the same working directory and
select the same result destination. Standard Azure Blob URLs mirror the
account, container, and blob path without SAS parameters, and distinguish
`versionid` and `snapshot`. Other URLs use host/path filenames with numeric
suffixes when names collide. Their query strings affect the keyed fingerprint,
not the filename. For derived paths, a separate `--output-dir` uses the same
relative Blob path or allocated basename as the saved JSON. Exact
`--result-json-file` and `--output-file` paths are never renumbered; with an
exact result file, generated output uses the sanitized URL basename.
The index never stores the full URL. This does not hide
host/path information or change shell history or the raw service response.
Reuse does not check URL freshness. If saving the JSON succeeded but the final
index update failed, `-u` can recover only when the file matches the expected
digest recorded before publication. A reservation without an expected digest
cannot be recovered.
When a selected destination uses a different spelling from its indexed path,
the CLI accepts it only when the filesystem confirms both names identify the
same existing directory entry. Reuse matches the indexed path by spelling,
ignoring case only on Windows. Another alias of the same entry, such as a
Windows 8.3 short name or a case variant on macOS, is not matched for reuse
and never overwrites the indexed result. An occupied exact result file or
deterministic Azure Blob result path is rejected; `--force` cannot replace
it through that alias. For generic URLs, an aliased result directory is
treated as a different index scope: `-u` reports no indexed result, and
`--force` can allocate a new numbered result. Use the original spelling to reuse.
A different hard link to the same file, or a distinct file on case-sensitive
storage, is never associated with the indexed result. Because
writes replace directory entries, separate hard links are also independent
destinations. An accepted spelling used with `--output json
--output-file` remains one shared destination: reuse leaves it untouched and
`--force` writes it once. A result directory at or beneath another URL's
reserved result path, including through an alias of an existing directory such
as an 8.3 short name, is rejected before allocation.
Keep the index at `./cu-results/.cu-url-index.json` in the working directory,
and keep its key in azd's private local user-config directory, separate from
`azd config` settings.
If only one is missing, URL operations fail closed; if both are deleted, the
URL-to-result mapping is lost and existing files are not adopted as indexed
results. Before analysis, the CLI rejects a batch if multiple inputs resolve to
the same keyed URL identity and result-destination scope. URL fragments do not
distinguish identities; generic URL query strings do, while recognized Blob SAS
authorization parameters do not. Blob `versionid` and `snapshot` remain
identity selectors.
URLs with embedded user information are rejected. After a successful analysis,
`--force` replaces an unverifiable file at a reserved result path and warns on
stderr. An existing, separate generated output is replaced only if the URL
already has a completed index entry. The index does not track the origin or
contents of that output; confirm `--output-dir` before reanalyzing. If the
entry is new or pending, move the existing output or choose an exact
`--output-file`.

Batch reports use `cu-cli/analyze-report/v2`, with `analyzed`, `reused`,
`skipped`, and `failed` statuses and counts; scripts must not expect the v1
`succeeded` status or count. The default batch report goes in `--output-dir`,
then `--result-json-dir`, then the working directory. `--report-file` overrides
this location and enables reporting for a single input. Reports are never
overwritten. If a report destination problem is detectable before analysis,
the command fails without analyzing. Dry-run still prints the per-input
preview before reporting the problem. A later report write failure returns
nonzero without removing completed results or retrying any analysis.
- Without an output directory, local batches write beside their inputs with
  pretty automatically disabled. An invocation with multiple inputs that
  includes a URL requires `--output-dir`; `--result-json-dir` and
  `--no-result-json` do not change this requirement.
- The report includes planned `result_json_path` and `output` values, or
  `null` for a path that does not apply. If a result or output destination
  cannot be checked or written, the report records the affected path, error,
  and `save-result-json` or `write-output` stage. Such a check failure fails
  only that input; it is not reported as a path conflict with other inputs or
  the report, and independent inputs and the report continue. Path-allocation
  conflicts do not have a stage. With `--usage`, unavailable usage is omitted; zero
  counters are preserved when usage is available.

```bash
# For two inputs without saved results, save original results beside each input.
azd ai cu analyze first.pdf second.pdf -a prebuilt-layout --on-existing error

# Reuse the saved JSON to render Markdown in a new directory; omit the pretty flag.
azd ai cu analyze first.pdf second.pdf -a prebuilt-layout -u --output-dir ./results
```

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
  --on-existing error \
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
Explicitly empty command flags are rejected; empty process/environment values
are treated as unset, except that an explicitly present empty `CU_API_KEY` is
rejected. `config set` rejects empty values; use `config unset` to
remove a user default.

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
the selected azd environment (`azd env set CU_ON_EXISTS skip`), and user defaults
(`azd ai cu config set CU_ON_EXISTS reuse`), in that order. Configured `reuse`
applies only to local inputs. Legacy `FOUNDRY_ENDPOINT` values are not an alias for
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
| `CU_ON_EXISTS` | Existing-result policy: `error` (default), `skip`, `reuse` (local only when configured), or `reanalyze`. Explicit policy flags take precedence. |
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
Human-readable diagnostics follow azd conventions: warnings are yellow and
errors are red. This includes provisioning guidance, retry validation, schema
suggestion warnings, and doctor readiness warnings. Follow-up action lines in
infrastructure generation and doctor reports use azd's bright-blue highlight.
Inline comments beside infrastructure next-step commands are gray, not blue.
Blank lines separate infrastructure prompts, execution summaries, and next steps.
Command failures and their suggestions are reported by azd.
Explicit JSON/none modes leave diagnostic text uncolored,
and structured result fields never contain added color escapes.

## Usage guidance

- Analyze supports `default`, `markdown`, and `json`; default and markdown
  select YAML front matter and Markdown, with pretty presentation enabled.
  Other commands retain their existing `default`, `json`, and `none` options.
  `doctor` defaults to readable diagnostics, and
  `infra generate` defaults to a readable project summary.
  Other commands, analysis summaries, dry runs, and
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
