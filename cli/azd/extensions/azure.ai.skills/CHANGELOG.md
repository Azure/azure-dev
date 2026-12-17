# Release History

## 1.0.2 (2026-12-17)

### Other Changes

- [[#11181]](https://github.com/Azure/azure-dev/pull/11181) Update Go to v1.27.5, which honors `SSL_CERT_FILE` and `SSL_CERT_DIR` instead of the OS certificate store on Windows and macOS when set.

## 1.0.1 (2026-12-03)

### Other Changes

- [[#10846]](https://github.com/Azure/azure-dev/pull/10846) Update Foundry project access preparation and RBAC error remediation to use the shared Foundry access module.

## 1.0.0 (2026-11-05)

### Other Changes

- [[#10836]](https://github.com/Azure/azure-dev/pull/10836) Remove Beta labels from command help and extension descriptions.

## 1.0.0-beta.10 (2026-10-29)

### Bugs Fixed

- [[#10774]](https://github.com/Azure/azure-dev/pull/10774) Fix HTTP 403 failures during skill creation and deployment by preparing developer data-plane access to newly provisioned Foundry projects.

## 1.0.0-beta.9 (2026-10-23)

### Other Changes

- [[#10571]](https://github.com/Azure/azure-dev/pull/10571) Update the minimum supported azd version to `1.37.0`.

## 1.0.0-beta.8 (2026-09-30)

### Features Added

- [[#9638]](https://github.com/Azure/azure-dev/pull/9638) Add `azd ai skill add` to author or update `azure.ai.skill` services in `azure.yaml` from inline instructions, `SKILL.md`, ZIP archives, or directories without modifying remote skills.

### Bugs Fixed

- [[#10104]](https://github.com/Azure/azure-dev/pull/10104) Reject explicitly supplied `--project-endpoint` flags on commands that do not use a project endpoint instead of silently ignoring them. Thanks @Siglud for the contribution!

### Other Changes

- [[#10104]](https://github.com/Azure/azure-dev/pull/10104) Improve `azd ai skill` help formatting, examples, and configuration and environment guidance. Thanks @Siglud for the contribution!

## 1.0.0-beta.7 (2026-09-24)

### Other Changes

- [[#10114]](https://github.com/Azure/azure-dev/pull/10114) Update gRPC to v1.83.2 to address the GHSA-2v4p-qf9q-27wj security advisory.
- [[#10128]](https://github.com/Azure/azure-dev/pull/10128) Update OpenTelemetry Go to v1.45.0 to address the GHSA-8wmf-6v46-5gfg security advisory.

## 1.0.0-beta.6 (2026-09-17)

### Other Changes

- [[#9841]](https://github.com/Azure/azure-dev/pull/9841) Add a shared best-effort telemetry reporting foundation without emitting new Skills usage events. Thanks @JerryYangKai for the contribution!

## 1.0.0-beta.5 (2026-09-04)

### Breaking Changes

- [[#9843]](https://github.com/Azure/azure-dev/pull/9843) Prefer `FOUNDRY_PROJECT_ENDPOINT` over `AZURE_AI_PROJECT_ENDPOINT` when both are set.

### Other Changes

- [[#9825]](https://github.com/Azure/azure-dev/pull/9825) Update gRPC to v1.83.1 to address the GHSA-vp52-pcj8-j9qc security advisory.

## 1.0.0-beta.4 (2026-08-20)

### Features Added

- [[#9622]](https://github.com/Azure/azure-dev/pull/9622) Reconcile archive-backed skills declared in `azure.yaml`, including `.zip` archives and directories with a root `SKILL.md`.

## 1.0.0-beta.3 (2026-08-06)

### Bugs Fixed

- [[#9326]](https://github.com/Azure/azure-dev/pull/9326) Track skill readiness and cleanup state so dependent agent deployments fail early with actionable guidance.

## 1.0.0-beta.2 (2026-07-09)

### Other Changes

- [[#9027]](https://github.com/Azure/azure-dev/pull/9027) Bump `golang.org/x/crypto` to v0.53.0 (and transitively `golang.org/x/net` to v0.55.0) to address security advisories.

## 1.0.0-beta.1 (2026-06-30)

### Features Added

- [[#8818]](https://github.com/Azure/azure-dev/pull/8818) The `azure.ai.skills` extension now registers an `azure.ai.skill` service-target host so `azd deploy`/`azd up` can upsert Foundry skills declared as `host: azure.ai.skill` services in `azure.yaml`.
- [[#8890]](https://github.com/Azure/azure-dev/pull/8890) Bump `requiredAzdVersion` to `>=1.27.0`.
- [[#8651]](https://github.com/Azure/azure-dev/pull/8651) Update Go to 1.26.4 and bump golang.org/x/crypto and golang.org/x/net. Thanks @hemarina for the contribution!

### Bugs Fixed

- [[#8791]](https://github.com/Azure/azure-dev/pull/8791) Fix silent data loss on SKILL.md round-trips: `ParseSkillMd` now extracts `license`, `compatibility`, and `allowed_tools` from front matter. Also removes dead code paths, fixes test-unsafe mutable globals, and adds missing validation.

## 0.1.1-preview (2026-06-05)

- [[#8509]](https://github.com/Azure/azure-dev/pull/8509) Accept `.zip` and
  directory inputs for `azd ai skill update --file`, matching `create` mode
  support and uploading new immutable skill versions from those inputs.

## 0.1.0-preview (2026-05-28)

- Initial preview release of the `azure.ai.skills` extension.
- Adds the `azd ai skill` command group on top of the versioned Foundry
  Skills API (`Foundry-Features: Skills=V1Preview`):
  - `azd ai skill create <name>` — creates a skill and uploads its first
    default version via `POST /skills/{name}/versions`. Modes: inline
    (`--description` + `--instructions`), SKILL.md file (`--file ./SKILL.md`),
    ZIP package via `multipart/form-data` (`--file ./skill.zip`), or a
    directory whose root contains `SKILL.md` (`--file ./skill-src/`) — the
    CLI packages the directory in memory and uploads it as multipart, so the
    output of `azd ai skill download` round-trips back through `create`
    without a manual zip step.
  - `azd ai skill update <name>` — uploads a new default version using the
    same inline / SKILL.md modes; ZIP and directory `--file` inputs are
    rejected with a pointer to `create --force`. Pass `--set-default-version
    <ver>` to repoint `default_version` at an existing version without
    uploading new content (`POST /skills/{name}`).
  - `azd ai skill show <name>` — returns `Skill { id, name, description,
    default_version, latest_version, created_at }`.
  - `azd ai skill list` — paginated, supports `--top` and `--orderby`.
  - `azd ai skill download <name>` — downloads the zip content from
    `GET /skills/{name}/content`, or `GET /skills/{name}/versions/{version}/content`
    when `--version` is passed. Extracts into `./.agents/skills/<name>/` by
    default; `--raw` writes the unmodified zip archive.
  - `azd ai skill delete <name>` — confirmation by default, `--force` to skip.
- Skill names follow the agentskills.io spec:
  `^[a-z0-9]([a-z0-9\-]*[a-z0-9])?$`, max 64 chars (lowercase only).
- Shares the Foundry project-endpoint resolution cascade with `azure.ai.projects`,
  reading `extensions.ai-projects.context.endpoint` (written by
  `azd ai project set`) first and falling back to the legacy
  `extensions.ai-skills.project.context.endpoint` and
  `extensions.ai-agents.project.context.endpoint` keys.
