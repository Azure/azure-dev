# Alpha Features

Alpha features are experimental capabilities under active development. They are gated behind feature flags and carry no stability guarantees.

## Enabling Alpha Features

### Per-feature

```bash
azd config set alpha.<featureName> on
azd config set alpha.<featureName> off
# or
azd config unset alpha.<featureName>
```

### All alpha features

```bash
azd config set alpha.all on
# Disable all:
azd config set alpha.all off
# or
azd config unset alpha.all
```

### In CI/CD

Set an environment variable for each feature. Both dot notation and underscore notation are supported — dots `.` in feature names can be kept as-is or replaced with underscores `_`:

```bash
export AZD_ALPHA_ENABLE_<FEATURE_NAME>=true
```

## Discovering Available Features

```bash
azd config list-alpha
```

This lists all currently available experimental features and their enabled/disabled status.

## What to Expect

- **No stability guarantees** — APIs, behavior, and configuration may change without notice
- **Possible removal** — Features may be pulled entirely if the approach doesn't work out
- **Feedback welcome** — Alpha features exist to collect signal; report issues and share impressions

## Adding a New Alpha Feature

When implementing a new alpha feature:

1. Register the feature ID and description in [`cli/azd/resources/alpha_features.yaml`](../../cli/azd/resources/alpha_features.yaml); `azd config list-alpha` reads this list
2. Guard all feature codepaths behind the flag check (see [`cli/azd/pkg/alpha`](../../cli/azd/pkg/alpha/alpha_feature_manager.go))
3. Document the flag in help text or docs so interested users can discover it

For stage definitions and graduation criteria, see [Feature Stages](feature-stages.md). For the original toggle design, see the [alpha feature toggle design](../../cli/azd/docs/design/alpha-feature-toggle.md).
