# Azure Developer CLI (azd) - Agent Instructions

<!-- cspell:ignore Errorf Chdir azapi gofmt golangci stdlib strconv Readdirnames preconfigures -->

Instructions for AI coding agents working with the Azure Developer CLI.

## Overview

Azure Developer CLI (azd) is a Go-based CLI for Azure application development and deployment. It handles infrastructure provisioning with Bicep/Terraform, app deployment, environment management, project and service lifecycle hooks, and features a gRPC-based extension framework.

## Directory Structure

```
cli/azd/
├── main.go              # Entry point
├── cmd/                 # Commands (ActionDescriptor pattern)
│   ├── root.go          # Command tree registration
│   ├── container.go     # IoC service registration
│   ├── actions/         # Action framework
│   └── middleware/      # Cross-cutting concerns (telemetry, hooks, extensions)
├── pkg/                 # Reusable public packages
│   ├── ioc/             # Dependency injection container
│   ├── project/         # Project configuration (azure.yaml), service targets, framework services
│   └── infra/           # Infrastructure providers (Bicep, Terraform)
│   ├── azapi/           # Azure APIs
│   └── tools/           # External tools
├── internal/            # Internal packages (telemetry, tracing)
├── test/                # Test utilities
├── extensions/          # First-party extensions
└── docs/                # Documentation
```

**Entry points**: `main.go` → `cmd/root.go` (command tree) → `cmd/container.go` (IoC registration)

**Tip**: Service registration in `cmd/container.go` shows all major components. To find where a feature is implemented, start with the command in `cmd/`, follow to the action, then trace service dependencies.

## Agency and MCP Tools

For Microsoft contributors, this repository's [`agency.toml`](../../agency.toml) preconfigures [Agency](https://aka.ms/agency) with Azure DevOps MCP access for the `azure-sdk` organization and Kusto MCP access to the `DevCli` database. Prefer these tools for ADO operations and authorized telemetry investigations. Do not expose customer-identifying data in issues, pull requests, logs, or generated artifacts.

### Checking Azure DevOps Pipelines

All repository-owned azd pipelines are in the Azure DevOps `internal` project:

- [Core and repository pipelines](https://dev.azure.com/azure-sdk/internal/_build?definitionScope=%5Cazure-dev) are under `\azure-dev`.
- [Extension pipelines](https://dev.azure.com/azure-sdk/internal/_build?definitionScope=%5Cazure-dev%5Cextensions) are under `\azure-dev\extensions`.

When investigating a pipeline:

- Start from the GitHub pull request check link when available. It identifies the exact Azure DevOps build and often the specific job.
- Otherwise, locate the relevant pipeline in the folders above.
- Correlate runs using the pull request number, commit SHA, and source branch.
- Inspect the failed or running job logs first. Distinguish the root failure from secondary warnings, infrastructure noise, or downstream failures.
- For releases, distinguish publishing from validation using the source branch and template parameters. For the core CLI pipeline, `DoPublish=true` identifies a publishing release run.

For an end-to-end core release roadmap, version correlation, and known recovery procedures, read
[Tracking and recovering an azd core release](../../docs/guides/releasing-azd.md).
Changelog preparation alone does not establish release completion.

## Development

Commands assume you are in `cli/azd`.

Mage is included in `go.mod`. Use `go tool mage <target>` instead of installing or invoking it separately.

### Build

```bash
go build
```

### Test

**Note**: In CI environments like inside a GitHub coding agent session, run `go build` first as the automatic build is skipped and the azd binary must exist for tests that spawn the CLI process. This applies to snapshot tests and functional tests in `test/functional/`.

```bash
# Specific test
go test ./pkg/project/... -run TestProjectConfig

# Update command snapshots (whenever command help text changes or new commands are added)
UPDATE_SNAPSHOTS=true go test ./cmd -run 'TestFigSpec|TestUsage'

# Unit tests only (can take up to 10 min)
go test ./... -short

# Full suite including E2E (can take 10+ min)
go test ./...

```

Test file patterns:
- Unit tests: `*_test.go` alongside source files
- Functional tests: `test/functional/`
- Shared mocks: `test/mocks/`

When writing tests, prefer table-driven tests. Use testify/mock for mocking.

### Pre-Commit Checklist

> **Tip**: The `/azd-preflight` Copilot skill runs all these checks and auto-fixes issues. See `.github/skills/azd-preflight/`.

Additional mage targets:

- `go tool mage schema:format` — format every JSON file below the repository's `schemas/` directory with four-space indentation.
- `go tool mage schema:check` — verify that every JSON file below the repository's `schemas/` directory is formatted.
- `go tool mage record` — re-record functional test cassettes against a live Azure subscription. Accepts an optional `-filter=TestName` flag to re-record specific tests. Typically only core maintainers need to run this; external contributors can rely on playback mode (the default) which requires no Azure access. Requires `azd auth login` and a configured test subscription (see `docs/testing/recording-functional-tests-guide.md`).
- `go tool mage generateProtos` — regenerate the checked-in Go, Python, and JavaScript protobuf bindings using the pinned containerized toolchain.
- `go tool mage coverage:pr` — preview the CI PR coverage gate locally before pushing. Resolves PR-touched `.go` files via `git merge-base origin/main HEAD` for the per-package summary, runs the diff against the latest `main` baseline, and fails (exit 2) on **either** breach type: any PR-touched package drops more than 0.5 pp, or overall coverage falls below 69% (defaults match CI; override via `COVERAGE_MAX_PACKAGE_DECREASE`, `COVERAGE_MIN_OVERALL`). See `docs/testing/code-coverage-guide.md` for details.
- `go tool mage updateGoVersion <version>` — bump the pinned Go toolchain version everywhere it is referenced (every `cli/azd` `go.mod`, the ADO `setup-go` template, Dockerfiles, and the devcontainer Go feature). `cli/azd/go.mod` is the source of truth enforced by the `validate-go-version` workflow. This is the single source of truth for the sync logic. Example: `go tool mage updateGoVersion 1.26.4`.

```bash
gofmt -s -w .
go fix ./...
golangci-lint run ./...
cspell lint "**/*.go" --relative --config ./.vscode/cspell.yaml --no-progress
../../eng/scripts/copyright-check.sh . --fix

# From repo root — spell check docs/misc files (mirrors CI cspell-misc.yml)
cd ../..
cspell lint "**/*" --relative --config ./.vscode/cspell.misc.yaml --no-progress
cd cli/azd
```

- **Line length**: 125 chars max for Go (enforced by `lll` linter); no limit for Markdown
- **Spelling (Go)**: Add technical terms to `cli/azd/.vscode/cspell.yaml` overrides
- **Spelling (docs/misc)**: Add terms to `.vscode/cspell.misc.yaml` overrides or `.vscode/cspell.global.yaml`
  - Use file-scoped `overrides` entries (not the global `words` list) for terms specific to one file
- **Copyright**: All Go files need the Microsoft header (handled by copyright-check.sh)
- **Code modernization**: `go fix ./...` applies automatic modernizations (e.g. `interface{}` → `any`,
  loop simplifications, use of `slices`/`maps` packages). CI enforces this check.

### Linting Details

The project uses `golangci-lint` with these key linters enabled (see `.golangci.yaml`):
- **`lll`** — max line length 125 characters (tab width 4). Break long lines with continuation.
- **`gofmt`** — standard Go formatting
- **`forbidigo`** — forbids `fmt.Print*` and `os.Stdout` in test files to prevent phantom CI failures (see [#8385](https://github.com/Azure/azure-dev/issues/8385)). Scoped to `*_test.go` only; allowlisted files that intentionally test stdout are excluded.
- **`gosec`** — security checks
- **`errorlint`** — correct `errors.Is`/`errors.As`/`errors.AsType` usage
- **`unused`** — detect unused code
- **`staticcheck`** — comprehensive static analysis

Common line-length issues and fixes:
```go
// BAD: 135 chars — too long for lll
if respErr, ok := errors.AsType[*azcore.ResponseError](err); ok && respErr.StatusCode == 404 { // already deleted

// GOOD: break the condition across lines
// Resource group is already deleted
if respErr, ok := errors.AsType[*azcore.ResponseError](err); ok &&
    respErr.StatusCode == 404 {
```

### Avoiding Unrelated go.mod/go.sum Changes

When running tools like CodeQL or `go mod tidy`, `go.mod` and `go.sum` files may be modified across multiple Go modules. **Only commit `go.mod`/`go.sum` changes that are relevant to the task.**

- **azd core changes** (`cli/azd/` excluding `extensions/`): Only commit `cli/azd/go.mod` and `cli/azd/go.sum`. Do NOT commit any `go.mod`/`go.sum` files in `cli/azd/extensions/`.
- **Extension changes** (`cli/azd/extensions/<extension-name>/`): Only commit `go.mod`/`go.sum` for the specific extension being modified.

If unrelated `go.mod`/`go.sum` files are staged, unstage them before committing.

## Key Patterns

### IoC Container (Dependency Injection)

Always use IoC for service registration—never instantiate services directly (see `cli/azd/cmd/container.go`):

```go
ioc.RegisterSingleton(container, func() *MyService {
    return &MyService{dep: ioc.Get[*Dependency](container)}
})
```

> **Warning**: A resolver must never register a new dependency into the container. Finish registering
> before you resolve. See [the IoC container contract](docs/engineering/concurrency-model.md#pkgiocnestedcontainer).

### Action-Based Commands

Commands implement the `actions.Action` interface, not traditional Cobra handlers:

```go
type myAction struct {
    svc *SomeService
}

func newMyAction(svc *SomeService) actions.Action {
    return &myAction{svc: svc}
}

func (a *myAction) Run(ctx context.Context) (*actions.ActionResult, error) {
    return &actions.ActionResult{
        Message: &actions.ResultMessage{Header: "Success"},
    }, nil
}
```

### Output Formatting

- Commands can support multiple output formats via `--output` flag like `json` and`table`
- Use structured output for machine consumption
- **Shell-safe output**: When emitting shell commands in user-facing messages (e.g., `cd <path>`), quote paths that may contain spaces. Use `fmt.Sprintf("cd %q", path)` or conditionally wrap in quotes
- **Consistent JSON types**: When adding fields to JSON output (`--output json`), match the types used by similar fields across commands. Don't mix `*time.Time` and custom timestamp wrappers (e.g., `*RFC3339Time`) in the same API surface

### CLI UX & Style

When working on CLI output, terminal UX, spinners, progress states, colors, or prompts, you **MUST read** the relevant style guide before making any changes or recommendations. Reference the right file for the flow you're working on:

📄 **`cli/azd/docs/style-guidelines/azd-style-guide.md`** — **core azd design patterns** (full path from repo root)

This file is the authoritative reference for core azd terminal UX patterns including:
- Progress report states (`(✓) Done`, `(x) Failed`, `(!) Warning`, `(-) Skipped`)
- Spinner type (bar-fill `|=======|`)
- Color conventions (`WithSuccessFormat`, `WithErrorFormat`, `WithHighLightFormat`, etc.)
- User input patterns (text input, list select, yes/no confirm)
- Prompt styling (`?` marker in bold blue, `[Type ? for hint]`, post-submit states)

📄 **`cli/azd/docs/style-guidelines/responsive-layout-style-guide.md`** — **responsive list and table layouts**

Read this file when adding or changing list-command output that uses `output.PrettyTableFormatter`. It documents full, compact, and stacked-row layouts, column priorities, grouping, status styling, and empty states.

📄 **`cli/azd/docs/style-guidelines/agentic-ux-style-guide.md`** — **agentic (AI / GitHub Copilot) UX patterns**

Read this file instead when working on the AI-driven / agentic experience (the "Set up with GitHub Copilot (Preview)" flow, the Copilot session runtime, and the `AgentDisplay` renderer). It documents the distinct magenta + glyph visual language for agent identity, tool activity, subagents, and thinking states.

> **Note**: These are two distinct visual systems. The core guide's patterns are **not enforced on extensions**, but extension developers are encouraged to follow them where applicable for consistency. Do **not** apply core azd status patterns to agentic flows (or vice versa) — pick the guide that matches the flow. Extension-specific UX is documented in `cli/azd/docs/extensions/extensions-style-guide.md`.

### Code Organization

- **Import order**: stdlib → external → azure/azd internal → local
- **Complex packages**: Consider using `types.go` for shared type definitions (3+ types)
- **Context propagation**: Pass `ctx context.Context` as the first parameter to functions that do I/O or may need cancellation
- **Don't duplicate logic across scopes**: When similar logic exists for multiple deployment scopes (e.g., resource group + subscription), extract shared helpers (e.g., `filterActiveDeployments()`) instead of copying code between scope implementations

### Error Handling

- Wrap errors with `fmt.Errorf("context: %w", err)` to preserve the error chain
- Consider using `internal.ErrorWithSuggestion` for straightforward, deterministic user-fixable issues
- Handle context cancellations appropriately
- **`ErrorWithSuggestion` completeness**: When returning `ErrorWithSuggestion`, populate **all** relevant fields (`Err`, `Suggestion`, `Message`, `Links`). `ErrorMiddleware` skips the YAML error-suggestion pipeline for errors already typed as `ErrorWithSuggestion`, so leaving fields empty means the user misses guidance that the YAML rule would have provided
- **Telemetry service attribution**: Only set `error.service.name` (e.g., `"aad"`) when an external service actually returned the error. For locally-generated errors (e.g., "not logged in" state checks), don't attribute to an external service — use a local classification instead
- **Scope-agnostic error messages**: Error messages and suggestions in `error_suggestions.yaml` should work across all deployment scopes (subscription, resource group, etc.). Use "target scope" or "deployment scope" instead of hardcoding "resource group"
- **Match links to suggestion text**: If a suggestion mentions multiple tools (e.g., "Docker or Podman"), the `links:` list must include URLs for all of them. Don't mention options you don't link to
- **Stale data in polling loops**: When polling for state changes (e.g., waiting for active deployments), refresh display data (names, counts) from each poll result rather than capturing it once at the start

### Architecture Boundaries

- **`ProjectManager` is target-agnostic**: `project_manager.go` should not contain service-target-specific logic (e.g., Container Apps details, Docker checks). Target-specific behavior belongs in the target implementations (e.g., `service_target_containerapp.go`) or in the `error_suggestions.yaml` pipeline. The project manager is an interface for service management and should not make assumptions about which target is running
- **Extension-specific documentation**: Keep extension-specific environment variables and configuration documented in the extension's own docs, not in core azd reference docs, unless they are consumed by the core CLI itself
- **Verify env vars against source**: When documenting environment variables, verify the actual parsing method in code — `os.LookupEnv` (presence-only) vs `strconv.ParseBool` (true/false) vs `time.ParseDuration` vs integer seconds. Document the expected format and default value accurately

### Concurrency

The graph-driven `up`/`provision`/`deploy` engine runs multiple service steps and (when `infra.layers[]` is configured) multiple layer provision steps in parallel. Several long-lived types now have explicit locking contracts that you MUST honor when adding new methods or write paths.

See [docs/engineering/concurrency-model.md](docs/engineering/concurrency-model.md) for the full list — `environment.Environment`, `environment.Manager`, `kubectl.Cli`, `containerAppTarget`/`aksTarget`, and `serviceManager` — and the rules for adding new concurrent state.

When adding a method that mutates one of these types: take the documented lock, hold it across the full read-modify-write, and run `go test -race` to catch missed locks (single-goroutine tests will not).

### Path Safety

- **Validate derived paths**: When deriving directory names from user input or template paths, always validate the result is not `.`, `..`, empty, or contains path separators. These can cause path traversal outside the working directory
- **Quote paths in user-facing output**: Shell commands in suggestions, follow-up messages, and error hints should quote file paths that may contain spaces

### Documentation Standards

- Find contributor docs from the [documentation hub](../../docs/README.md). Implementation pages live in
  topic folders indexed by [`docs/README.md`](docs/README.md); add new pages to the matching folder and its index
- Public functions and types must have Go doc comments
- Comments should start with the function/type name
- Document non-obvious dependencies or assumptions
- **Changelog entries**: Generally defer `CHANGELOG.md` updates for core and extensions to release/version-bump PRs. Exceptions are reasonable when a PR is intentionally also preparing a release, such as for a hotfix
- **Help text consistency**: When changing command behavior, update **all** related help text — `Short`, `Long`, custom description functions used by help generators, and usage snapshot files. Stale help text that contradicts the actual behavior is a common review finding
- **No dead references**: Don't reference files, scripts, directories, or workflows that don't exist in the PR. If a README lists `scripts/generate-report.ts`, it must exist. If a CI table lists `eval-human.yml`, it must be included
- **PR description accuracy**: Keep the PR description in sync with the actual implementation. If the description says "server-side filtering" but the code does client-side filtering, update the description

#### Environment Variables Documentation

The file `cli/azd/docs/environment/environment-variables.md` is the single source of truth for every environment
variable `azd` reads. When adding or modifying an `os.Getenv` / `os.LookupEnv` call:

1. Add the variable to the appropriate section in `docs/environment/environment-variables.md`.
2. Include a one-line description that explains what it controls and its default if non-obvious.
3. Place debug/internal variables under **Debug Variables** with the unsupported warning.

Use the `AZD_` prefix for new azd-owned controls. Keep names required by external platforms, tools, and
established project or integration contracts. See the
[azd style guide](docs/style-guidelines/azd-style-guide.md#environment-variable-naming).

#### Adding or Changing Telemetry (Events & Fields)

`azd` telemetry coverage is tracked by an ongoing metrics audit whose authoritative spec lives in
`docs/specs/metrics-audit/`. When you add or change a telemetry event or field you MUST update the
code, **all** telemetry docs, and the coverage test in the same change — otherwise the audit, the
public reference, and downstream Kusto/LENS consumers drift out of sync. Verify every claim against
**actual code behavior**, not comments.

When adding or reviewing extension telemetry, read the
[attribute naming rules](docs/extensions/extension-telemetry.md#name-attributes-for-their-scope)
before choosing or approving field names.

**1. Code**

- **Field** — define an **exported, package-level** `AttributeKey` var in
  `cli/azd/internal/tracing/fields/fields.go` (this file holds the field/key definitions; within the
  same package `features.go` holds feature-name attribute values and `domains.go` the Azure
  host-domain table). Every field MUST set a `Classification` (e.g. `SystemMetadata`,
  `OrganizationalIdentifiableInformation`, `EndUserPseudonymizedInformation`) and a
  `Purpose` (`FeatureInsight` / `BusinessInsight` /
  `PerformanceAndHealth`); telemetry metadata also includes the optional `Endpoint` and
  `IsMeasurement` members. Do not add new `CustomerContent` collection.
- **First-party extension field** — keep the runtime `ReportUsage` map key as a string literal or
  same-package compile-time constant and declare its final `ext.*` name as an exported
  `AttributeKey` in `cli/azd/extensions/telemetry/fields.go`. Declarations are shared by final key
  across first-party extensions; reuse an existing key only when its meaning, allowed values,
  classification, and purpose are identical. Run
  `go test ./extensions/telemetry`; repository validation rejects undeclared or dynamically keyed
  fields, missing classification/purpose/endpoint metadata, measurements, and `CustomerContent`.
  If a value would require `CustomerContent`, do not report it.
- **Event** — define a constant in `cli/azd/internal/tracing/events/events.go` following the
  `prefix.noun.verb` value convention. It must be an exported string `const` whose Go identifier
  contains `Event` (end it with `Prefix` for a prefix-match group) so repository metadata tooling
  discovers it.
- **Emit** at the call site via `tracing.Start` (spans/events) plus `tracing.SetUsageAttributes`
  or `span.SetAttributes` (attributes). Always pass a `fields.AttributeKey` method
  (e.g. `fields.MyKey.String(v)` / `.Bool(v)` / `.Int(v)`) — never a raw
  `attribute.String("my.key", v)`. Telemetry metadata is derived from exported
  `AttributeKey` declarations; raw literal keys bypass that contract and are rejected by
  `TestNoRawTelemetryAttributes` (`cli/azd/cmd/telemetry_test.go`). Dynamic `ext.*` keys are the
  only sanctioned exception.
- **Follow the field's hashing and omission rules.** Use `fields.StringHashed` /
  `fields.StringSliceHashed` (`cli/azd/internal/tracing/fields/key.go`) where hashing is required.
  Preserve documented raw-value exceptions and omission rules in the
  [schema's hashing reference](../../docs/specs/metrics-audit/telemetry-schema.md#hashing).
  Prefer counts or fixed categories to customer-derived names; ask a maintainer when the
  supported inputs or classification are unclear.

**2. Documentation — keep all of these in sync**

- `docs/reference/telemetry-data.md` — public, user-facing reference for every event/field. Add to
  **Events Reference** / **Fields Reference** with a one-line description, value type
  (string/bool/number), and applicable events/commands; note conditional or feature-gated behavior
  under **Data Nuances & Gotchas** and/or **Feature → Telemetry Mapping**.
- `docs/specs/metrics-audit/telemetry-schema.md` — authoritative schema: add a row with the OTel
  key, classification, purpose, whether it is hashed, whether it is a measurement, and the allowed
  enum values.
- `docs/specs/metrics-audit/feature-telemetry-matrix.md` — command→telemetry inventory: update the
  command's row (and/or the Cross-Cutting Subsystems table) and the ✅/⚠️/❌ coverage flags.
- `docs/specs/metrics-audit/privacy-review-checklist.md`. Follow the contributor checklist and
  copy its **PR checklist template** into your PR description. Update the checklist when the
  process changes; keep per-field hashing rules in `telemetry-schema.md`.

**3. Tests**

- `cli/azd/cmd/telemetry_test.go` — classify the command in exactly one of
  `commandsWithSpecificTelemetry` / `commandsWithOnlyGlobalTelemetry` (both lists are kept sorted),
  and add field-constant assertions where applicable.

**4. Privacy & downstream**

- Assess every telemetry change against the approved collection and handling scope using the
  [privacy review checklist](../../docs/specs/metrics-audit/privacy-review-checklist.md).
  A new field or event does not automatically require a separate formal review. Have a maintainer
  confirm existing coverage or identify the required additional review before uncovered collection
  begins.
- For code review, follow the checklist's
  [reviewer guidance](../../docs/specs/metrics-audit/privacy-review-checklist.md#for-reviewers)
  and ask a maintainer to assess coverage when it is unclear.
- Record implementation, metadata deployment, and downstream verification separately, with owners
  for any follow-up.
- If the field is queried downstream, coordinate Kusto-function / cooked-table / dashboard updates
  per the recurring process in `docs/specs/metrics-audit/audit-process.md`.

### Modern Go

This project uses Go 1.26. Use modern standard library features:

- **`slices`, `maps`, `cmp` packages**: Use for searching, sorting, cloning, and iterating—avoid manual loops
- **Iterators**: Use `range` over functions/iterators (e.g., `maps.Keys()`, `slices.All()`)
- **Built-ins**: Use `min()`, `max()`, `clear()` directly
- **Range over integers**: `for i := range 10 { }`

### Modern Go Patterns (Go 1.26+)
- Use `new(val)` not `x := val; &x` - returns pointer to any value.  
    Go 1.26 extends `new()` to accept expressions, not just types.  
    Type is inferred: `new(0) → *int`, `new("s") → *string`, `new(T{}) → *T`.  
    DO NOT use `x := val; &x` pattern — always use `new(val)` directly.  
    DO NOT use redundant casts like `new(int(0))` — just write `new(0)`.  
    Before:
    ```go
    timeout := 30
    debug := true
    cfg := Config{
        Timeout: &timeout,
        Debug:   &debug,
    }
    ```

    After:
    ```go
    cfg := Config{
        Timeout: new(30),   // *int
        Debug:   new(true), // *bool
    }
    ```

- Use `errors.AsType[T](err)` not `errors.As(err, &target)`.
    ALWAYS use errors.AsType when checking if error matches a specific type.

    Before:
    ```go
    var pathErr *os.PathError
    if errors.As(err, &pathErr) {
        handle(pathErr)
    }
    ```

    After:
    ```go
    if pathErr, ok := errors.AsType[*os.PathError](err); ok {
        handle(pathErr)
    }
    ```

- Use `slices.SortFunc(items, func(a, b T) int { return cmp.Compare(a.Name, b.Name) })` instead of `sort.Slice`
- Use `slices.Clone(s)` instead of `append([]T{}, s...)`
- Use `slices.Sorted(maps.Keys(m))` instead of collecting keys and sorting them separately
- Use `http.NewRequestWithContext(ctx, method, url, body)` instead of `http.NewRequest(...)`
- Use `wg.Go(func() { ... })` instead of `wg.Add(1); go func() { defer wg.Done(); ... }()`
- Use `for i := range n` instead of `for i := 0; i < n; i++` for simple counted loops
- Use `t.Context()` instead of `context.Background()` in tests
- Use `t.Chdir(dir)` instead of `os.Chdir` plus a deferred restore in tests
- Run `go fix ./...` before committing; CI enforces these modernizations

### Testing Best Practices

- **Test the actual rules, not just the framework**: When adding YAML-based error suggestion rules, write tests that exercise the rules end-to-end through the pipeline, not just tests that validate the framework's generic matching behavior
- **Search for prior art before adding helpers**: Search `test/`, `pkg/osutil`, and the package under test before adding cleanup, retry, process, or platform-specific helpers. Reuse or promote existing behavior and extract shared test utilities instead of creating parallel implementations
- **Isolate persistent user state**: Functional tests that install extensions or mutate config, auth, cache, or other user-level state must set `AZD_CONFIG_DIR` to a dedicated `tempDirWithDiagnostics(t)` directory on the CLI env, preserving both the parent environment and existing CLI env (`append(os.Environ(), cli.Env...)`) and setting `AZURE_DEV_COLLECT_TELEMETRY=no` so the telemetry background writer doesn't hold files open in the temp dir. Tests that only use the existing login should leave `AZD_CONFIG_DIR` unset
- **Make cleanup process-safe**: Wait for spawned commands to finish, register cleanup when state is created, and report failures. Use `osutil.RemoveAll` for directories containing executed binaries because Windows may retain transient locks; keep retries at the filesystem boundary instead of adding test sleeps. Since `t.Context()` is canceled before cleanup runs, use a separate bounded context when cleanup needs one
- **Isolate Docker client state**: Functional tests that run local Docker builds or logins should set `DOCKER_CONFIG` to a directory under `tempDirWithDiagnostics(t)`. This prevents parallel tests and Docker Desktop from sharing mutable context metadata or credentials
- **Guard fixture type assertions**: Check presence and type with `require` before casting values loaded from maps, JSON, environment files, or recordings. A raw type assertion panic can abort the package and hide the initiating failure
- **Use correct env vars for testing**:
  - Non-interactive mode: `AZD_FORCE_TTY=false` (not `AZD_DEBUG_FORCE_NO_TTY`, which doesn't exist)
  - No-prompt mode: use the `--no-prompt` flag for core azd commands; `AZD_NO_PROMPT=true` is only used for propagating no-prompt into extension subprocesses
  - Suppress color: `NO_COLOR=1` — always set in test environments to prevent ANSI escape codes from breaking assertions
  - Recording setup: use `AZD_TEST_AZURE_SUBSCRIPTION_ID`, `AZD_TEST_TENANT_ID`, and `AZD_TEST_AZURE_LOCATION`. For multi-tenant user logins, also set `AZURE_TENANT_ID` to prevent azd's tenant picker
- **Keep provision validation consistent between record and playback**: `validation.provision` is a user config key, not an environment variable. Do not disable it only while recording a cassette; either keep it enabled and handle possible warning prompts deterministically or ensure playback uses the same config
- **TypeScript test patterns**: Use `catch (e: unknown)` with type assertions, not `catch (e: any)` which bypasses strict mode
- **Reasonable timeouts**: Set test timeouts proportional to expected execution time. Don't use 5-minute timeouts for tests that shell out to `azd --help` (which completes in seconds)
- **Efficient directory checks**: To check if a directory is empty, use `os.Open` + `f.Readdirnames(1)` instead of `os.ReadDir` which reads the entire listing into memory
- **Cross-platform paths**: When resolving binary paths in tests, handle `.exe` suffix on Windows (e.g., `azd` vs `azd.exe` via `process.platform === "win32"`)
- **Test new JSON fields**: When adding fields to JSON command output (e.g., `expiresOn` in `azd auth status --output json`), add a test asserting the field's presence and format
- **No unused dependencies**: Don't add npm/pip packages that aren't imported anywhere. Remove dead `devDependencies` before submitting
- **Keep terminal output on the injected writer**: Commands and UX components must pass the caller's `io.Writer` to every nested spinner, prompt, cursor, and formatter. In tests, use `t.Log`/`t.Logf` for diagnostics and `io.Discard` or `&bytes.Buffer{}` for UX writers. Raw stdout corrupts `go test -json` and creates phantom CI failures. `forbidigo` blocks direct writes in tests, but production writer propagation still needs buffer-based coverage. See [#8385](https://github.com/Azure/azure-dev/issues/8385)

## MCP Tools

Tools follow `server.ServerTool` interface from `github.com/mark3labs/mcp-go/server`:
- Constructor: `NewXXXTool() server.ServerTool`
- Handler: `handleXXX(ctx, request) (*mcp.CallToolResult, error)`
- Snake_case names (e.g., `azd_plan_init`)

### Go Module Versioning

Go module version tags (`cli/azd/vX.Y.Z`) are created alongside each CLI release tag (`azure-dev-cli_X.Y.Z`). Extension developers should use semver references in `go.mod` instead of pseudo-versions. See `docs/engineering/sdk-versioning.md` for details.

When cutting a release, `eng/scripts/Update-CliVersion.ps1` automatically updates both `cli/version.txt` and `pkg/azdext/version.go` to keep versions in sync.

### Go Dependency Version Synchronization

`cli/azd/go.mod` is the source of truth for dependencies directly shared by core and first-party Go extensions.
Run `go tool mage checkDependencyVersions` to validate alignment or `go tool mage syncDependencyVersions` to update unapproved
mismatches. Temporary exceptions must be exact, issue-linked entries in `dependency-versions.json`. See
`docs/engineering/dependency-version-sync.md` for the policy and workflow.

## Extensions

First-party azd extensions live in `cli/azd/extensions/`.

To build:

```bash
cd cli/azd/extensions/<extension-name>

# Build using developer extension (for local development)
azd x build

# Or build using Go directly
go build
```

## Documentation

Feature-specific docs are in `docs/` — refer to them as needed. Some key docs include:

- `docs/style-guidelines/azd-style-guide.md` - Core azd CLI style guide (colors, spinners, progress states, terminal UX)
- `docs/style-guidelines/responsive-layout-style-guide.md` - Responsive list and table layouts
- `docs/style-guidelines/agentic-ux-style-guide.md` - Agentic UX patterns (magenta styling and status symbols)
- `docs/style-guidelines/new-azd-command.md` - Adding new commands
- `docs/extensions/extension-framework.md` - Extension development using gRPC extension framework
- `docs/style-guidelines/guiding-principles.md` - Design principles
- `docs/observability/tracing-in-azd.md` - Tracing/telemetry guidelines
- `docs/engineering/sdk-versioning.md` - Go module versioning for extension developers

## CI / GitHub Actions

When creating or modifying GitHub Actions workflows:

- **Always declare `permissions:`** explicitly with least-privilege (e.g., `contents: read`). All workflows in the repo should have this block for consistency
- **Keep workflows readable**: Prefer separate scripts for substantial logic so it can be edited and tested directly. For `pull_request_target`, execute only trusted repository code, never code from the PR.
- **Don't overwrite `PATH`** using `${{ env.PATH }}` — it's not defined in GitHub Actions expressions and will wipe the real PATH. Use `echo "$DIR" >> $GITHUB_PATH` instead
- **Cross-workflow artifacts**: `actions/download-artifact@v4` without `run-id` only downloads artifacts from the *current* workflow run. Cross-workflow artifact sharing requires `run-id` and `repository` parameters
- **Prefer Azure DevOps pipelines** for jobs that need secrets or Azure credentials — the team uses internal ADO pipelines for authenticated workloads in this public repo
- **No placeholder steps**: Don't add workflow steps that echo "TODO" or list directories without producing output. If downstream steps depend on generated files, implement the generation or remove the dependency

### GitHub authentication in Azure DevOps

When adding or changing GitHub API access in a pipeline:

- Always use the shared [GitHub App login template](../../eng/common/pipelines/templates/steps/login-to-github.yml) instead of personal access tokens. Generate the token in the job that needs it and map `GH_TOKEN` explicitly to the consuming task. See [publish-cli-winget.yml](../../eng/pipelines/templates/steps/publish-cli-winget.yml) for an example.
- Check the documentation or source for the exact tool version in use. Some tools recommend passing tokens through an environment variable or credential store instead of a command-line argument because arguments may be recorded in logs or diagnostic files.

## Copilot Code Review

When reviewing code in Copilot Code Review, also use the azd-code-reviewer skill to look for azd-specific criteria.

### Required extension contract review

For every PR review, including fork PRs, inspect the complete changed-file list
first. If any file under `cli/azd/extensions/` changed, follow the mandatory
contract review pass in the [shared extension guide](extensions/AGENTS.md#required-pr-review-pass)
before general review lenses, even when `azd-code-reviewer` is not loaded.

### CLI behavior and domain filtering

- Explicit CLI arguments and flags take precedence over defaults. Do not prompt
  toward a different default when the user supplied a valid value; preserve
  deterministic `--no-prompt` behavior for CI and scripts.
- Reject an explicitly set flag when the code path would silently ignore it.
  Use `cmd.Flags().Changed("<name>")` to detect explicit flags and return a clear
  error for unsupported combinations.
- When filtering AI models or quota data by location, associate location-specific
  usage data only with models available in that location. Empty or unknown usage
  data from another location must not make a model eligible elsewhere; add
  regression coverage for cross-location quota cases.
