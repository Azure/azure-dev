# Release History

<!-- cspell:ignore Yimin -->

## 1.0.1 (2026-12-17)

### Other Changes

- [[#11181]](https://github.com/Azure/azure-dev/pull/11181) Update Go to v1.27.5, which honors `SSL_CERT_FILE` and `SSL_CERT_DIR` instead of the OS certificate store on Windows and macOS when set.

## 1.0.0 (2026-11-05)

### Other Changes

- [[#10836]](https://github.com/Azure/azure-dev/pull/10836) Remove Preview labels from command help and extension descriptions.

## 1.0.0-beta.11 (2026-10-23)

### Other Changes

- [[#10571]](https://github.com/Azure/azure-dev/pull/10571) Update the minimum supported azd version to `1.37.0`.

## 1.0.0-beta.10 (2026-10-15)

### Features Added

- [[#10242]](https://github.com/Azure/azure-dev/pull/10242) Add creator dispatch identity through `--dispatch-identity creator` and `authorization.identity` while preserving the identity of existing routines.
- [[#10242]](https://github.com/Azure/azure-dev/pull/10242) Add `--tenant-id` to select the authentication tenant for remote routine commands.

### Bugs Fixed

- [[#10426]](https://github.com/Azure/azure-dev/pull/10426) Fix routine deployment to resolve `FOUNDRY_PROJECT_ENDPOINT` from the active azd environment before falling back to `AZURE_AI_PROJECT_ENDPOINT`.
- [[#10393]](https://github.com/Azure/azure-dev/pull/10393) Fix Linux amd64 binaries requiring the build agent's GLIBC version so the extension can start on Debian Bullseye.

## 1.0.0-beta.9 (2026-10-08)

### Breaking Changes

- [[#10350]](https://github.com/Azure/azure-dev/pull/10350) Standardize authored Routine properties on camelCase to maintain consistency across properties and extensions, and reject the former snake_case spellings with replacement guidance.

## 1.0.0-beta.8 (2026-09-30)

### Bugs Fixed

- [[#10104]](https://github.com/Azure/azure-dev/pull/10104) Reject explicitly supplied `--project-endpoint` and `--timeout` flags on commands that do not make routine HTTP requests instead of silently ignoring them. Thanks @Siglud for the contribution!

### Other Changes

- [[#10104]](https://github.com/Azure/azure-dev/pull/10104) Improve `azd ai routine` help formatting, examples, and configuration and environment guidance. Thanks @Siglud for the contribution!

## 1.0.0-beta.7 (2026-09-24)

### Other Changes

- [[#10114]](https://github.com/Azure/azure-dev/pull/10114) Update gRPC to v1.83.2 to address the GHSA-2v4p-qf9q-27wj security advisory.
- [[#10128]](https://github.com/Azure/azure-dev/pull/10128) Update OpenTelemetry Go to v1.45.0 to address the GHSA-8wmf-6v46-5gfg security advisory.

## 1.0.0-beta.6 (2026-09-10)

### Features Added

- [[#9632]](https://github.com/Azure/azure-dev/pull/9632) Update Foundry Routines commands and service-target deployments to use the GA API.

### Bugs Fixed

- [[#9632]](https://github.com/Azure/azure-dev/pull/9632) Fix routine service deployments for guest and multi-tenant users by authenticating through the user-access tenant.

## 1.0.0-beta.5 (2026-09-04)

### Features Added

- [[#9758]](https://github.com/Azure/azure-dev/pull/9758) Resolve local `$ref` manifests for `azure.ai.routine` services during deployment. Thanks @Yimin-Jin for the contribution!
- [[#9736]](https://github.com/Azure/azure-dev/pull/9736) Add `azd ai routine add` to author file-backed Routine services in `azure.yaml`. Thanks @Yimin-Jin for the contribution!

### Other Changes

- [[#9825]](https://github.com/Azure/azure-dev/pull/9825) Update gRPC to v1.83.1 to address the GHSA-vp52-pcj8-j9qc security advisory.

## 1.0.0-beta.4 (2026-08-06)

### Features Added

- [[#9079]](https://github.com/Azure/azure-dev/pull/9079) Add service-scoped environment support for Foundry routine services while preserving project-wide fallback behavior.

## 1.0.0-beta.3 (2026-07-16)

### Other Changes

- [[#9103]](https://github.com/Azure/azure-dev/pull/9103) Pin internal azd module dependency to released version.

## 1.0.0-beta.2 (2026-07-09)

### Bugs Fixed

- [[#8419]](https://github.com/Azure/azure-dev/issues/8419) Increase the default routines write timeout and add `--timeout` / `AZURE_AI_ROUTINES_HTTP_TIMEOUT` overrides so cold recurring routine creates are not cancelled before AgentIdentity binding completes.
- [[#8986]](https://github.com/Azure/azure-dev/pull/8986) Fix `azd ai routine` commands failing to decode routine responses when the service returns numeric (Unix epoch) timestamp values for fields such as schedule `created_at` and timer `triggers.<name>.at`.

## 1.0.0-beta.1 (2026-06-30)

### Features Added

- [[#8818]](https://github.com/Azure/azure-dev/pull/8818) `azd deploy` now expands `${VAR}` references in a routine's `action.input` against the azd environment, leaving Foundry server-side `${{...}}` expressions untouched.
- [[#8890]](https://github.com/Azure/azure-dev/pull/8890) Bump `requiredAzdVersion` to `>=1.27.0`.
- [[#8651]](https://github.com/Azure/azure-dev/pull/8651) Update Go to 1.26.4 and bump golang.org/x/crypto and golang.org/x/net. Thanks @hemarina for the contribution!

### Bugs Fixed

- [[#8790]](https://github.com/Azure/azure-dev/pull/8790) Fix hidden command visibility nit and add unit tests for the `azure.ai.routines` client.

## 0.1.0-preview (2026-05-28)

- Initial preview release of the `azure.ai.routines` extension for managing
  Microsoft Foundry Routines from the CLI.
- Adds the `azd ai routine` command group with `create`, `update`, `show`,
  `list`, `delete`, `enable`, `disable`, `dispatch`, and `run list` commands,
  plus YAML/JSON manifest-based authoring with timer, recurring, GitHub issue,
  and custom triggers and `agent-response` / `agent-invoke` actions.
- Uses the shared Foundry project-endpoint resolution cascade with
  `azure.ai.projects` and includes improved guidance when the extension is run
  outside an initialized azd project.