# Deployment

Implementation details for provisioning infrastructure and setting up deployment pipelines.

| Page | What you will find |
|---|---|
| [Bicep parameter substitution](bicep-parameter-substitution.md) | How azd resolves `${VAR}` from the environment in `*.parameters.json` files. For `.bicepparam` files, use `readEnvironmentVariable()`. |
| [Provision state](provision-state.md) | How azd skips unchanged ARM deployments by comparing provision state. |
| [Provision cancellation](provision-cancellation.md) | What happens to an in-flight Azure deployment when a user presses Ctrl+C. |
| [Manual pipeline configuration](manual-pipeline-config.md) | The steps `azd pipeline config` automates, and how to perform them yourself. |

For the end-to-end flow, see the [provisioning pipeline architecture](../../../../docs/architecture/provisioning-pipeline.md).

Return to the [CLI implementation docs](../README.md).
