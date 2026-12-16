---
applyTo: "**"
---
# Documentation maintenance

This repository uses a structured documentation system under `docs/` at the repo root.
When making changes to the codebase, keep the documentation current.

## Documentation structure

```text
docs/
├── README.md          — Documentation index and navigation
├── concepts/          — Core mental models, terminology, feature lifecycle
├── guides/            — Task-oriented how-tos for contributors
├── reference/         — Schemas, flags, environment variables, feature status
├── architecture/      — System overviews, design context, ADRs
└── specs/             — Detailed feature specifications and audits
```

## When to update documentation

- **New command or flag:** Update `docs/guides/adding-a-new-command.md` if the pattern changes; update `docs/reference/feature-status.md` with the new feature's stage.
- **User-visible behavior change:** Update relevant command docs/help when behavior affects workflows, especially `--no-prompt` or CI/script semantics.
- **New environment variable:** For variables read by core azd, add them to `cli/azd/docs/environment/environment-variables.md` (canonical), and keep `docs/reference/environment-variables.md` in sync when appropriate. Document extension-only variables in the extension's own documentation.
- **New extension capability:** Update `docs/architecture/extension-framework.md` and `docs/guides/creating-an-extension.md`.
- **Feature stage change:** Update `docs/reference/feature-status.md` when a feature graduates (alpha → beta → stable).
- **New concept or term:** Add it to `docs/concepts/glossary.md`.
- **Architecture decision:** Create a new ADR using the template at `docs/architecture/adr-template.md`.
- **New hosting target or language:** Update `docs/reference/feature-status.md` and `docs/concepts/glossary.md`.
- **Product rebrand or compatibility name:** Use the current product name in user-facing prose, while preserving legacy/internal identifiers only where required by code, telemetry, APIs, or compatibility.

## Documentation placement guide

| Content type | Location |
|---|---|
| Term or concept definition | `docs/concepts/glossary.md` |
| Contributor how-to | `docs/guides/` |
| Configuration reference | `docs/reference/` |
| System design or ADR | `docs/architecture/` |
| Detailed feature specification or audit | `docs/specs/` |
| Authentication and networking implementation | `cli/azd/docs/auth-and-networking/` |
| IDE and host integration protocols | `cli/azd/docs/integrations/` |
| Environment variables and secrets | `cli/azd/docs/environment/` |
| Project hooks and template file handling | `cli/azd/docs/project/` |
| Provisioning, Bicep parameter substitution, and deployment pipelines | `cli/azd/docs/deployment/` |
| Command implementation and completion generation | `cli/azd/docs/commands/` |
| Tracing implementation | `cli/azd/docs/observability/` |
| Test recording and code coverage | `cli/azd/docs/testing/` |
| Concurrency, SDK versioning, dependency policy, and API migrations | `cli/azd/docs/engineering/` |
| Implementation design details | `cli/azd/docs/design/` |
| Extension development details | `cli/azd/docs/extensions/` |
| Code style standards | `cli/azd/docs/style-guidelines/` |

Link each new page from its folder's `README.md` so readers can reach it from the
[documentation hub](../../docs/README.md).
Add implementation pages to an existing topic directory rather than the `cli/azd/docs/` root.
Keep old root paths as descriptive pointers when moving pages, and update repository-wide inbound references
and each moved page's relative links. If a known inbound link targets a section, keep that anchor on the
pointer page and link directly to the new section. The root pointer pages are not the owning documentation.

Style guide remains a top-level concept in the documentation hub, linking directly to the existing
`cli/azd/docs/style-guidelines/azd-style-guide.md` entry point. Keep the style guide files in place.

## Documentation standards

- Use clear, concise language
- Use [Microsoft sentence-style capitalization](https://learn.microsoft.com/en-us/style-guide/capitalization#sentence-style-capitalization-in-titles-and-headings)
  for titles and headings. Capitalize the first word and the first word after a colon, and preserve the casing of
  proper nouns, acronyms, and code identifiers.
- Link to detailed implementation docs in `cli/azd/docs/` rather than duplicating content
- Keep tables and lists scannable
- Include code examples where they aid understanding
- Verify environment-variable docs against source behavior and generated config shapes. Distinguish values that `azd` reads directly from template substitutions, and document Bicep parameter files using the nested `parameters.<name>.value` shape rather than flattened JSON.
