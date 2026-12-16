# Alpha Features

This page covers how to turn alpha features on and off, find them, and add new ones. For what alpha features promise,
see the [alpha feature toggle design](../../cli/azd/docs/design/alpha-features.md).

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

Set an environment variable for each feature. Uppercase the entire feature ID and replace dots with underscores.

```bash
# For the feature ID aks.helm:
export AZD_ALPHA_ENABLE_AKS_HELM=true
```

## Discovering Available Features

```bash
azd config list-alpha
```

This lists all currently available experimental features and their enabled/disabled status.

## Adding a New Alpha Feature

When implementing a new alpha feature:

1. Register the feature ID and description in [`cli/azd/resources/alpha_features.yaml`](../../cli/azd/resources/alpha_features.yaml); `azd config list-alpha` reads this list
2. Add a matching `alpha.<feature-id>` entry to [`cli/azd/resources/config_options.yaml`](../../cli/azd/resources/config_options.yaml) so the flag appears in `azd config options`
3. Guard all feature codepaths behind the flag check (see [`cli/azd/pkg/alpha`](../../cli/azd/pkg/alpha/alpha_feature_manager.go))
4. Document the flag in help text or docs so interested users can discover it

For stage definitions and graduation criteria, see [Feature Stages](feature-stages.md).
