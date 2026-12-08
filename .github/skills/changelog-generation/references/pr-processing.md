# PR Processing

## PR Number Extraction

Extract the PR number from the commit subject using these patterns (in order):

1. **Dual PR numbers** (check first): if the commit subject contains **two or more** `(#NNNN)` patterns (e.g., `Fix auth error (#7233) (#7235)`), use the **rightmost** match in the subject line as the canonical PR number — it is typically the merge/backport PR. Record earlier matches as aliases to prevent re-processing.
2. **Squash merge** (single match): if exactly one `(#1234)` pattern is found in the commit subject line, use it as the PR number.
3. **Merge commit**: look for `Merge pull request #1234 from user/branch`.
4. **Fallback** (if no pattern matches): query by commit SHA:
   ```bash
   gh api repos/Azure/azure-dev/commits/<SHA>/pulls --jq '.[0].number'
   ```

## Exclusion Rules

Exclude changes that are **primarily**:

- Tests or test infrastructure only
- Documentation-only changes (`*.md`, `CODEOWNERS`, etc.) with no functional impact
- Pure refactors, cleanup, or renames with no user-visible impact
- CI/build/release infrastructure changes
- Automated dependency bumps that are purely maintenance

**Keep in changelog** even if they look like dependency updates:
- Updates to user-facing tools (Bicep CLI, GitHub CLI, Terraform provider versions)

**Core-only additional exclusions:**
- Extension-only changes under `cli/azd/extensions/` (these belong in the extension's own changelog)

**Multi-scope PRs** (touching both core and extensions): if a PR modifies files in both `cli/azd/` (core) and `cli/azd/extensions/` (extension), include it in the **core** changelog only if there are meaningful core changes. The extension changelog should reference the PR independently when generating the extension's release notes.

**Alpha/beta-gated features**: features that require an alpha feature flag (`pkg/alpha`) at the time of release are excluded from the changelog. Include them in the release where they are promoted to public preview (beta) or GA. When processing a "promote to beta/GA" PR, write the entry as a new feature under `### Features Added` — not as an `### Other Changes` item.

When uncertain whether a change has user impact, **include it** — the user can remove it during the Step 5 review. Specifically, these borderline categories should default to **included**:
- Bug fixes that change observable CLI behavior (even if the bug was in flag parsing or output formatting)
- Changes to help text, error messages, or CLI output visible to users
- UX improvements that reduce noise or improve readability of output

**Quick reference examples:**

| Change | Decision |
|--------|----------|
| Improved error message when Docker is not installed | Include |
| UX improvement to help text or `--help` output | Include |
| Bug fix in flag parsing that changes CLI behavior | Include |
| Typo fix in internal developer docs (`*.md` in `eng/`) | Exclude |
| Refactor with no user-visible change | Exclude |
| Updated dependency that changes CLI output format | Include |

## External Contributor Detection

1. Get the PR author's GitHub handle.
2. Query the `@Azure/azure-dev-core` GitHub team members (once per run) and compare handles case-insensitively:
   ```bash
   gh api orgs/Azure/teams/azure-dev-core/members --paginate --jq '.[].login'
   ```
3. Also check if `@{handle}` appears as a whitespace-delimited token in `.github/CODEOWNERS` (case-insensitively), which covers extension owners and serves as a fallback if the team API query fails due to permissions.
4. If the author is not in `@Azure/azure-dev-core` and not found in `.github/CODEOWNERS`, treat them as an external contributor.

If querying GitHub team membership fails, note the fallback to `.github/CODEOWNERS` and err on the side of attributing (a core member getting a "thanks" is harmless; an external contributor not getting one is not).

## Entry Format

Each entry uses this exact format:

```
- [[#PR]](https://github.com/Azure/azure-dev/pull/PR) User-facing description.
```

**Writing guidelines:**
- Start with a verb: **Add**, **Fix**, **Update**, **Improve**, **Remove**
- Describe the user-visible impact, not the implementation detail
- Keep entries to one concise sentence
- For bugs: prefer "Fix \<user-visible problem\>" phrasing (e.g., "Fix panic when deploying without Docker installed")
- For included dependency updates, name only the dependency and target version, for example, `Update gRPC to v1.83.2.` Do not include vulnerability identifiers, advisory descriptions, or other update rationale.

**Attribution** — append for external contributors only:

```
- [[#PR]](https://github.com/Azure/azure-dev/pull/PR) Description. Thanks @handle for the contribution!
```

## Category Classification

Assign each entry to exactly one category:

| Category | When to Use |
|----------|-------------|
| `### Features Added` | New capabilities, commands, options, integrations |
| `### Breaking Changes` | Removed/renamed commands, changed defaults, behavior changes requiring user action |
| `### Bugs Fixed` | Corrections to incorrect behavior, crash fixes, error handling improvements |
| `### Other Changes` | Performance improvements, dependency updates with user impact, telemetry, minor UX polish |

**Extension style adaptation**: if the target extension's existing `CHANGELOG.md` uses flat bullet lists without category headings, omit categories and list all entries as simple bullets under the version header. Inspect the most recent 2-3 entries to determine the style.
