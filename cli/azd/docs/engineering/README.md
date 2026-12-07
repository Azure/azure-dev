# Engineering

Codebase-wide engineering contracts and policies for the azd Go module.

| Page | What you will find |
|---|---|
| [Concurrency model](concurrency-model.md) | The concurrency contracts the parallel execution engine places on long-lived service types. |
| [Go module versioning](sdk-versioning.md) | How the `cli/azd` module is tagged and how extension developers should depend on it. |
| [Dependency version synchronization](dependency-version-sync.md) | Keeping Go dependencies shared by azd core and first-party extensions in sync with `cli/azd/go.mod`. |
| [Environment-state API migration](environment-state-api-migration.md) | Exported Go APIs that now return errors, and how callers should migrate. |

Return to the [CLI implementation docs](../README.md).
