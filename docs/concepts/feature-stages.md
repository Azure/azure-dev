# Feature Stages

azd uses a three-stage lifecycle to graduate features from experimental to fully supported.

## Stages

### Alpha

- Behind a feature flag — must be explicitly opted into
- Enable per-feature: `azd config set alpha.<name> on`
- Enable all: `azd config set alpha.all on`
- In CI: set `AZD_ALPHA_ENABLE_<NAME>=true`
- No stability guarantees — may be removed or redesigned
- No commitment to advance to beta; "it didn't work" and removing the code is a valid outcome
- Recommended only for non-business-critical use
- Discoverable via `azd config list-alpha`

### Beta

- Available by default (no feature flag needed)
- Functional and supported, but may undergo breaking changes
- Actively collecting user feedback

### Stable

- Fully supported with backward compatibility guarantees
- Complete documentation on [aka.ms/azd](https://aka.ms/azd)
- Breaking changes follow a deprecation process

## Graduation Criteria

For a feature to move from alpha → beta, **all** of the following must be met:

1. The initial feature specification is approved by PM, engineering, and Design
2. PM and engineering team have completed a formal review meeting to sign off on advancement
3. Documented on DevHub and in CLI help text
4. Positive user feedback signal

This page owns the stage definitions and graduation criteria. For the current status of all features, see [Feature Status](../reference/feature-status.md).

For enabling and adding alpha features, see [Alpha Features](alpha-features.md).
