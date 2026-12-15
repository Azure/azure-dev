# Preflight Checks Reference

The `go tool mage preflight` command runs the following checks in order. Each check, its
purpose, and the automated fix strategy are listed below.

## 1. Formatting (`gofmt`)

**Command**: `gofmt -s -l .` (from `cli/azd/`)
**Passes when**: No files are listed (all files are formatted).
**Auto-fix**: `gofmt -s -w .`

## 2. Code Modernization (`go fix`)

**Command**: `go fix -diff ./...` (from `cli/azd/`)
**Passes when**: No diff output (all modernizations already applied).
**Auto-fix**: `go fix ./...`

## 3. Copyright Headers

**Command**: `eng/scripts/copyright-check.sh .` (from `cli/azd/`, run via bash/sh)
**Passes when**: All `.go` files have the Microsoft copyright header.
**Auto-fix**: `eng/scripts/copyright-check.sh . --fix`

## 4. Lint (`golangci-lint`)

**Command**: `golangci-lint run ./...` (from `cli/azd/`)
**Passes when**: Zero lint findings.
**Auto-fix**: Analyze each finding and apply the appropriate code change. Common
issues include:
- `lll` (line too long) — break long lines
- `gosec` — address security findings
- `errorlint` — use `errors.Is`/`errors.As`/`errors.AsType` correctly
- `unused` — remove dead code
- `staticcheck` — fix static analysis warnings

## 5. Go Spell Check (`cspell`)

**Command**: `cspell lint "**/*.go" --relative --config ./.vscode/cspell.yaml --no-progress` (from `cli/azd/`)
**Passes when**: No unknown words found.
**Auto-fix**: For legitimate technical terms, add them to `cli/azd/.vscode/cspell.yaml`
using file-scoped `overrides` entries (not the global `words` list). For actual
typos, fix the spelling in source code.

## 6. Misc/Docs Spell Check (`cspell-misc`)

**Command**: `cspell lint "**/*" --relative --config ./.vscode/cspell.misc.yaml --no-progress`
(from the repository root)
**Passes when**: No unknown words are found in miscellaneous and documentation files.
**Auto-fix**: Fix typos. Add legitimate terms to file-scoped `overrides` entries in
`.vscode/cspell.misc.yaml`.

## 7. JSON Schema Formatting (`schema:check`)

**Command**: `go tool mage schema:check` (from `cli/azd/`)
**Passes when**: Every `.json` file below the repository's `schemas/` directory
uses four-space indentation and one trailing newline.
**Auto-fix**: `go tool mage schema:format`

## 8. Build (`go build`)

**Command**: `go build ./...` (from `cli/azd/`)
**Passes when**: Compilation succeeds with zero errors.
**Auto-fix**: Analyze compiler errors and fix the source code. Common causes:
- Missing imports
- Type mismatches
- Undefined symbols
- Syntax errors

## 9. Unit Tests (`go test -short`)

**Command**: `go test ./... -short -cover -count=1` (from `cli/azd/`)
**Passes when**: All tests pass.
**Auto-fix**: Analyze test failures and fix the root cause in source code or
tests. Do NOT skip or delete failing tests — fix them.

## 10. Playback Tests (Functional)

**Command**: Discovers test recordings in `test/functional/testdata/recordings/`
and runs matching functional tests with `AZURE_RECORD_MODE=playback`.
**Passes when**: All playback tests pass.
**Auto-fix**: Analyze failures. If the test logic is wrong, fix it. If a
recording is stale, add the test name to `excludedPlaybackTests` in
`cli/azd/magefile.go` with a reason string — but only as a last resort after
confirming the recording genuinely needs re-recording.

## Conditional: Changed CHANGELOG Spell Check

**Command**: `cspell lint "<changelog-path>" --relative --config "<cspell-config>"
--no-progress` (from the repository root)
**Runs when**: One or more tracked or untracked `CHANGELOG.md` files have changed.
**Passes when**: Every changed changelog has no unknown words.
**Config resolution**: Starting in the changelog's directory, select the nearest `cspell.yaml`
or `.vscode/cspell.yaml` while walking toward the repository root. Fall back to
`cli/azd/.vscode/cspell.yaml` when no nearer config exists.
**Auto-fix**: Fix typos. For contributor attributions, verify the GitHub username against the
linked PR author or GitHub account, then add the exact alias to
`.vscode/cspell-github-user-aliases.txt` in case-insensitive alphabetical order. Do not add
unverified handles. Add other valid terms to a `CHANGELOG.md` file-scoped override in the
resolved owning config.

## Prerequisites

Before running preflight, these tools must be installed:

- **Go** (version matching `cli/azd/go.mod`)
- **golangci-lint**: `GOTOOLCHAIN=go1.27.5 go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0`
- **cspell**: `npm install -g cspell@8.13.1`
- **GitHub CLI (`gh`)**: install from https://cli.github.com/
- **bash or sh**: On Windows, Git for Windows provides this

The versioned `go install` command does not use the repository's `go.mod` to select
its toolchain. Set `GOTOOLCHAIN` explicitly so golangci-lint is built with Go 1.27.5.

Mage is declared as a tool in `cli/azd/go.mod`; `go tool mage` downloads the pinned
version when needed.
