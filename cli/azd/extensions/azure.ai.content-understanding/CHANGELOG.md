# Release History

## 0.1.3-preview (2026-12-18)

### Features Added

- Save complete `azd ai cu analyze` responses by default, beside local inputs
  or under `./cu-results/` for URLs. Use `--reuse` (`-u`) to render a saved
  result without another analysis, analyzing only when none exists;
  `--on-existing reuse-only` to never analyze; `--force` (`-f`) to analyze
  again (charges may apply); or `--no-result-json` to opt out of automatic
  result saving. A saved result is reused only when its `analyzerId` and
  `apiVersion` match the current selection.
- Write a per-input JSON report by default for batch analysis. Use
  `--report-file` to choose a report path or request a report for a single input.

### Breaking Changes

- `azd ai cu analyze --output json` no longer prints a single result's JSON to
  stdout when the result JSON is saved, which is the default. It prints one
  `SAVED:` or `REUSED:` line naming the file to stderr instead. Scripts that
  parsed stdout should read the saved `*.result.json` file. JSON is still
  printed to stdout with `--no-result-json` and no `--output-file`.
- `--on-existing skip` and `CU_ON_EXISTS=skip` are removed and now fail with
  guidance. Use `reuse` (`-u`), which also skips an existing output, renders a
  missing output from a valid saved result, and analyzes when none exists.
- By default, `azd ai cu analyze` fails an input if its saved result or requested
  output already exists. Use `-u` to reuse a saved result or `-f` to analyze
  again. A skipped single-input run under `reuse` leaves stdout empty; use
  `--report-file` to capture its status.
- `azd ai cu analyze` no longer prints a JSON execution summary to stdout when
  it writes files or runs a batch. Stdout contains only analysis results; stderr
  names saved files and the report. Read per-input statuses and usage from the
  report (`--report-file` for a single input).
- Analysis reports now use `cu-cli/analyze-report/v2`. Update scripts to accept
  `analyzed` and `reused` in place of `succeeded`, and use
  `counts.analyzed + counts.reused` for the total success count.

### Bugs Fixed

- Show command errors on the terminal when stdout is redirected, for example
  `azd ai cu analyze invoice.pdf > out.md`. azd still writes its text-mode
  copy of the error to stdout.

## 0.1.2-preview (2026-11-12)

### Features Added

- Pretty-print single analysis results by default, with Markdown tables/cards
  and JSON syntax coloring. Use `--pretty=false` (`-p=false`) for original stdout
  content. Usage and dry-run support pretty presentation.
- Add explicit `--output markdown`, equivalent to `default`.
- Use theme-adaptive syntax highlighting for JSON terminal previews.
- Include requested Markdown usage in YAML front matter for stdout and saved results.

### Breaking Changes

- Remove `--llm-input` immediately: use `--output markdown` for true or
  `--output json` for false. Remove analyze's `--output none` without replacement.
- Redirected analysis output now uses uncolored pretty presentation by default;
  use `--pretty=false` to retain original Markdown/HTML.
- Markdown stdout with `--usage` no longer uses a JSON wrapper.

### Other Changes

- Improve the readability of `azd ai cu version` text output.
- Highlight commands, paths, and identifiers in infrastructure generation
  guidance, and use blue text for wizard questions. Respect `NO_COLOR`.

## 0.1.1-preview (2026-11-03)

### Features Added

- Add an interactive infrastructure generation wizard covering subscription,
  environment, region, resource naming, and access permissions. Explain the
  workflow before subscription selection, then summarize generated files and
  deployment steps. Explicit inputs take precedence; `--no-prompt` skips prompts.
  Show a readable generation summary by default and a structured result with
  `--output json`.
- List all supported process environment variables, accepted values, defaults,
  scopes, and precedence in `azd ai cu env-var` / `env-var --help`.
  Use `env-var list` to inspect set values with secrets redacted.
- Accept `infra generate --subscription` with a subscription name or ID, overriding
  azd defaults without prompting. Reject missing or ambiguous matches instead of
  falling back to another subscription.
- Support optional CU data-plane API-key authentication through process
  `CU_API_KEY` only, without saving keys in azd configuration or requiring
  azd sign-in. Keep Entra ID as the default and for provisioning and
  cross-resource copy.

### Breaking Changes

- Remove `CU_AUTH_MODE`; existing process or saved-environment values are ignored.
  Use process `CU_API_KEY` to opt into key authentication, or unset it to use
  Entra ID.

### Other Changes

- Prefix saved provisioning inputs with `CU_`. Regeneration migrates older
  `FOUNDRY_*` and `AZD_ASSIGN_ROLES` inputs per environment while preserving
  existing new-key values; older projects continue to work without regeneration.
- Save postprovision model-selection and configuration choices in per-environment
  azd configuration instead of dedicated environment values. Continue to read
  older saved values when the new settings are absent.
- Prefix Bicep deployment outputs with `_CU_PROVISIONED_` to distinguish them
  from runtime settings. Postprovision saves runtime `CU_ENDPOINT` separately.
  Existing generated projects and their saved output names remain supported.

## 0.1.0-preview (2026-10-27)

- Initial preview of Azure Content Understanding commands under `azd ai cu`,
  using Azure Developer CLI sign-in and environments.
- Analyze documents and media from local files or URLs, including batch
  processing and saved results. Create, manage, validate, and test custom
  analyzers.
- Save global CU defaults, configure resource model mappings, check setup
  readiness, and generate an azd/Bicep project for resource provisioning and
  model setup.
