# Alpha Feature Toggle Design

This document preserves the original design for the alpha feature toggle. For current instructions on enabling,
discovering, and adding alpha features, see [Alpha Features](../../../../docs/concepts/alpha-features.md). For current
stage definitions and graduation criteria, see [Feature Stages](../../../../docs/concepts/feature-stages.md).

## Main requirement

As a customer, I can explicitly ask `azd` to unblock and show any alpha functionality. The features are not finalized,
so they can change or be removed in future releases.

The strategy to ask `azd` to toggle between modes is:

- Enable all experimental features: `azd config set alpha.all on`
- Enable a specific experimental feature: `azd config set alpha.featureName on`
- Disable all experimental features: `azd config unset alpha.all` or `azd config set alpha.all off`
- Disable a specific experimental feature: `azd config unset alpha.featureName` or `azd config set alpha.featureName off`

In CI, the on/off mode can be configured using environment variables with the following scheme:

- `AZD_ALPHA_ENABLE_<name>`: the feature ID uppercased, with dot (`.`) characters replaced by underscores (`_`).

## Alpha feature

All features start as alpha features (experimental). In this phase, the goal is to receive sufficient usage to get
meaningful feedback about the feature's design, functionality, and user experience.

### Definition

- These features are under active development.
- They are hidden behind a feature flag, which interested users must explicitly opt into. The flags should be
  documented in product help or docs for discoverability.
- There are no guarantees about the long-term stability or supportability of experimental features; they may contain
  bugs or expose bugs if used.
- There is no commitment that the team plans to advance the feature to preview or stable; it is an experiment.
- A reasonable outcome is that the experiment does not work and the code is removed.
- Alpha features are recommended for non-business-critical uses because of potential incompatible changes in
  subsequent releases.

### Advancement criteria

- The initial feature specification is approved by PM, engineering, and Design.
- PM and engineering hold a formal review meeting to sign off on advancement to the next phase.
- The feature is documented on DevHub and has product help text.
- User feedback indicates that the experience is successful.

## Announcing in-preview features

The Azure Developer CLI can list available experimental features with:

```bash
azd config list-alpha
```

Customers can also refer to the release notes to discover changes to the list of experiments.
