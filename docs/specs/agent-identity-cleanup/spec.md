# Agent identity cleanup on `azd down`

<!-- cspell:ignore Entra -->

Tracks [#10964](https://github.com/Azure/azure-dev/issues/10964). This draft proposes product behavior that is not yet implemented.

## Background and problem

When a user creates a Microsoft Foundry agent with `azd ai` or `azd up`, Foundry creates an agent instance identity in Microsoft Entra, and for some agent types such as Digital Workers it also creates or references an identity blueprint. Today, `azd down` leaves those identities in the tenant because of two gaps:

- Foundry does not delete agent identities on project deletion. Deleting an Azure resource group or Foundry project deletes the Azure resources but leaves Microsoft Entra agent identities intact.
- `azd down` deletes Azure infrastructure without asking Foundry to delete the agents first. When a user reuses an existing Foundry project, `azd down` keeps that project, so only `azd` records which agents it deployed.

### No Microsoft Graph permissions required

Many users lack Microsoft Graph or Microsoft Entra administrator permissions to delete applications or service principals. Instead of calling Microsoft Graph, `azd` asks Foundry to delete the agents before Azure deletes the Foundry project. That request uses the user's normal Foundry permissions, and Foundry deletes the agent instance identities on the backend.

## Rollout scope

We propose a two-phase rollout.

| Phase | Projects covered | Impact and guidance |
| --- | --- | --- |
| Phase 1 | Managed Foundry projects using `infra.provider: microsoft.foundry`. This includes the default `azd ai agent init` flow and ejected Bicep from `azd ai agent init --infra` or `--infra=bicep`. | `azd down` deletes agents before deleting the Foundry project. |
| Phase 2 | Projects using custom `bicep` or `terraform` infrastructure providers, including `azd ai agent init --infra=terraform`. | Phase 1 does not cover these projects. Use the manual workaround below until Phase 2 releases or Foundry adds service-side cleanup on project deletion. |

### Why we defer Bicep and Terraform to Phase 2

With `infra.provider: microsoft.foundry`, `azd down` calls `Destroy` directly on the provisioning provider in `azure.ai.projects`, which handles its own confirmation prompt. After confirmation, `Destroy` will use a shared Foundry agent cleanup client to delete agents before removing Azure resources. Phase 1 needs neither a post-confirmation hook in `azd` core nor a callback to `azure.ai.agents`.

Custom `bicep` and `terraform` projects skip the Foundry extension. They run through `azd` core's built-in infrastructure providers, which have no Foundry agent logic. Three `azd` core limitations prevent safe cleanup for those providers:

- **`azd` core has no post-confirmation pre-delete hook.** Each built-in provider prompts for confirmation inside its own delete flow. Deleting agents before that prompt would delete active agents even if the user chooses "No" or cancels. Safe cleanup requires a confirmed pre-delete hook between `azd` core and extensions.
- **`azd` core does not hand off resources to extensions.** Built-in `bicep` and `terraform` providers inspect Azure deployments or Terraform state. Before Azure resource deletion starts, `azd` core does not send extensions the confirmed list of Foundry projects that `azd` is about to delete.
- **Terraform runs its own confirmation prompt.** In interactive mode without `--force`, `azd` core invokes `terraform destroy`, which asks the user for "yes" or "no" itself. To delete agents before Terraform removes infrastructure, `azd` core must generate a destroy plan, prompt the user itself, delete the agents, and apply the saved plan.

## Phase 1 user experience

| Scenario | `azd down` behavior |
| --- | --- |
| Deleting a new Foundry project created by `azd` | After the user confirms once or passes `--force`, `azd` asks Foundry to delete the agents in the project before deleting Azure resources. Passing `--purge` without `--force` still prompts first. Deleting an agent removes all its versions and ends active sessions because `azd` deletes the entire project. This covers hosted, prompt, voice, and workflow agents, including deployments created before this update. |
| Reusing an existing Foundry project | `azd down` keeps the existing project and deletes no agents or identities inside it. It prints the manual cleanup command, `azd ai agent delete <name> --force`. |
| Shared resource group | Project ownership determines agent cleanup, not resource group ownership. When `azd` did not create the resource group, `azd` deletes agents only in a Foundry project that `azd` created for the current environment, leaving reused existing projects and other projects intact. |
| User cancels, runs in non-interactive mode without `--force`, or runs `azd down` on another layer | `azd` deletes no agents or identities. |
| Microsoft 365 Digital Workers, tracked in [#9615](https://github.com/Azure/azure-dev/issues/9615), or custom shared blueprints | `azd` skips agent deletion and prints a warning so `azd down` does not affect a shared identity blueprint, another agent's identity, or a published Microsoft 365 user. |
| Voice agents | `azd` deletes voice agents before the hosted agents they depend on. Voice deployments may reuse external telephony bindings. `azd` leaves those bindings intact and prints a warning with a link to [telephony cleanup steps](https://github.com/Azure/azure-dev/blob/main/cli/azd/extensions/azure.ai.agents/README.md#prompt-voice-telephony-bindings). |
| Private virtual network, firewall, missing permissions, or Foundry error | `azd` prints a warning and continues deleting the Azure resource group so Azure billing stops. It prints known Microsoft Entra identity IDs and links to [Microsoft Entra cleanup guidance](https://learn.microsoft.com/en-us/entra/agent-id/howto-delete-agent-identity) for manual deletion. |
| Agent already deleted or rerunning `azd down` | `azd` exits without error. |

Phase 1 also adds these changes:

- `azd down` deletes Teams Activity Bots, local agent session state, and stale local identity records after removing the project.
- `azd ai agent delete` clears saved local Microsoft Entra identity records.
- New deployments record whether the current environment created the agent, so a future release may add opt-in cleanup for existing Foundry projects.

## Platform limitations outside `azd`

Foundry and Microsoft Entra control three remaining behaviors even after `azd` deletes an agent through Foundry:

- **Identity blueprints may stay behind.** Deleting an agent through Foundry removes its agent instance identity. Its identity blueprint and blueprint service principal remain until Foundry enables automatic blueprint cascade deletion for the subscription.
- **Microsoft Entra soft-deletes agent identities.** Microsoft Entra places deleted agent identities in a [30-day recovery window](https://learn.microsoft.com/en-us/entra/agent-id/concept-agent-identity-deletion) instead of purging them on delete. Running `azd down --purge` does not purge agent identities or release Microsoft Entra quota on delete.
- **Deletions outside `azd` leave identities in the tenant.** Deleting a Foundry project or resource group through the Azure Portal or Azure CLI does not run `azd` cleanup. Those paths depend on Foundry service-side cleanup on project deletion.

## Guidance today

Is it safe to delete leftover Microsoft Entra identities by hand?

- Yes. Delete leftover identities after you delete the agent and its Foundry project and confirm no other agent shares that identity or blueprint.
- Wait if you reused an existing Foundry project with a running agent.

How do you avoid leftover agent instance identities today and on Phase 2 setups?

- Run `azd ai agent delete <name> --force` before deleting the Foundry project, then run `azd down`. That removes the agent instance identity, while any identity blueprint and blueprint service principal still depend on Foundry service-side cleanup or manual identity cleanup.

## Open questions

Does this direction look good before we start implementing?

1. Should we support `microsoft.foundry` projects in Phase 1 and defer custom `bicep` and `terraform` setups to Phase 2?
2. Should Phase 1 leave agents intact in existing Foundry projects and print a manual cleanup command instead of prompting to delete them?
3. Should we note in [#10964](https://github.com/Azure/azure-dev/issues/10964) and documentation that Phase 1 deletes agent instance identities into Microsoft Entra's 30-day recovery window, while identity blueprints and deletions outside `azd` depend on Foundry service-side changes?
