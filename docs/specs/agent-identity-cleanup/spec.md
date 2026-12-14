# Agent identity cleanup on `azd down`

<!-- cspell:ignore Entra -->

- **Issue:** Relates to [#10964](https://github.com/Azure/azure-dev/issues/10964)
- **Status:** Draft (PM review; proposed product behavior, not yet implemented)

## Background and customer problem

When a customer creates a Microsoft Foundry agent with `azd` (`azd ai` / `azd up`), Foundry creates identities for that agent in Microsoft Entra: an **agent instance identity** and an **identity blueprint**.

Today, running `azd down` deletes the Azure resource group and Foundry project directly without deleting the agents first. As a result, the agents' Microsoft Entra identities remain behind as orphaned objects in the customer's tenant.

Two gaps combine to cause this:

- **Foundry service gap:** Deleting an Azure resource group or Foundry project does not currently trigger automatic service-side cleanup of agent identities in Microsoft Entra.
- **`azd` CLI gap:** `azd down` deletes Azure infrastructure without asking Foundry to delete the agents while the project is still alive. When customers reuse an existing Foundry project that `azd down` preserves, the project is never deleted at all, so `azd` is the only tool aware of the agents it deployed.

**Key design principle (no Microsoft Graph permissions required):** Developers frequently lack Microsoft Graph or Entra administrator rights to delete applications or service principals directly. Instead of calling Microsoft Graph, `azd` asks Foundry to delete the agents while the Foundry project is still live using the user's normal Foundry permissions, letting Foundry remove the Entra instance identities on the backend.

## Rollout scope

Propose a two-phase rollout:

| Phase | Projects covered | Customer impact and guidance |
| --- | --- | --- |
| **Phase 1 (this proposal)** | Managed Foundry projects (`infra.provider: microsoft.foundry`), covering both the default `azd ai agent init` experience and ejected Bicep (`azd ai agent init --infra` / `--infra=bicep`). | Automatically cleans up agents during `azd down` when the Foundry project is being deleted. |
| **Phase 2 (future, if still needed)** | Projects using custom `bicep` or `terraform` infrastructure providers, including `azd ai agent init --infra=terraform`. | Until Phase 2 ships (or Foundry enables automatic service-side cleanup on project deletion), customers on these setups should run `azd ai agent delete <name> --force` before `azd down`. |

### Why Bicep and Terraform are deferred to Phase 2

Managed Foundry projects (`microsoft.foundry`) are orchestrated by the Foundry extension, which already owns the confirmation prompt and teardown sequence before deleting the resource group, so agent cleanup fits cleanly right after the user confirms.

By contrast, custom `bicep` and `terraform` projects bypass the Foundry extension and run through **`azd` core's built-in infrastructure providers**, which do not understand Foundry agents. Supporting them safely is blocked by three `azd` core limitations:

- **No post-confirmation, pre-delete hook in `azd` core:** Today, `azd down` does not run pre-delete or post-delete extension hooks, and each built-in provider handles its own confirmation prompt inside teardown. Deleting agents *before* confirmation would break cancel safety (choosing **No** or canceling would still wipe live agents). Supporting cleanup safely requires adding a new confirmed pre-delete hook between `azd` core and extensions.
- **No shared resource handoff from `azd` core to extensions:** Built-in `bicep` and `terraform` providers only inspect generic Azure deployments or Terraform state. `azd` core does not currently pass the confirmed list of Foundry projects about to be deleted to extensions before infrastructure deletion begins.
- **Terraform controls its own confirmation prompt:** In interactive mode (without `--force`), `azd` core delegates directly to `terraform destroy`, which asks the user for `yes/no` itself. `azd` cannot safely delete agents before `terraform destroy` runs without reworking `azd` core's Terraform teardown experience (generating a destroy plan, taking over confirmation inside `azd`, cleaning up agents, and then applying the saved plan).

Separating Phase 2 lets us deliver cleanup quickly for the primary `azd ai agent init` and `--infra=bicep` journeys while keeping `azd` core changes minimal. If Foundry enables service-side identity cleanup on project deletion before Phase 2 starts, Phase 2 may no longer be needed.

## Proposed user experience (Phase 1)

| Scenario | `azd down` behavior |
| --- | --- |
| **Deleting a new Foundry project created by `azd`** | After the user confirms teardown once (or passes `--force`), `azd` asks Foundry to delete the agents in the project being removed before deleting the Azure resources. Covers hosted, prompt, voice, and workflow agents, including older deployments created before this update. |
| **Reusing an existing Foundry project** | `azd down` keeps the existing project intact and does **not** automatically delete any agents or identities inside it. Prints a clear reminder with the manual cleanup command: `azd ai agent delete <name> --force`. |
| **Shared resource group** | When the resource group is not exclusively owned by `azd`, agent cleanup is limited to the Foundry project associated with the current environment so unrelated projects in the same resource group are not touched. |
| **User cancels, runs non-interactively without `--force`, or tears down an unrelated layer (`azd down <other-layer>`)** | Leave all agents and identities untouched. |
| **Microsoft 365 Digital Workers ([#9615](https://github.com/Azure/azure-dev/issues/9615)) or custom shared blueprints** | Skip automatic agent deletion and display a clear warning so teardown does not affect a shared identity blueprint, another agent's identity, or a published Microsoft 365 user. |
| **Voice agents** | Remove voice agents before any hosted agents they depend on. Because voice deployments can reuse external telephony bindings, `azd` does not delete bindings automatically and warns with a link to [telephony cleanup steps](https://github.com/Azure/azure-dev/blob/main/cli/azd/extensions/azure.ai.agents/README.md#prompt-voice-telephony-bindings). |
| **Private network (VNet / firewall), missing permissions, or transient Foundry error** | Show a visible warning and continue deleting the Azure resource group so teardown and cost cleanup are never blocked. Print known Entra identity IDs and link to [Microsoft Entra cleanup guidance](https://learn.microsoft.com/en-us/entra/agent-id/howto-delete-agent-identity) for manual cleanup. |
| **Agent already deleted or rerunning `azd down`** | Complete cleanly without error. |

Phase 1 also includes two related user-facing improvements:

- **Post-teardown cleanup restored:** Completing `azd down` cleans up associated items such as Teams Activity Bots, local agent session state, and stale local identity records for the deleted project.
- **Cleaner manual delete and future reused-project support:** `azd ai agent delete` also clears saved local Entra identity records, and new deployments begin recording whether this environment originally created the agent so opt-in cleanup for reused projects can be considered in the future.

## Key product rules and trade-offs

- **Single confirmation and cancel safety:** Users confirm `azd down` once. Agents are never deleted before confirmation succeeds (or `--force` is passed), so canceling or interrupting leaves all live agents intact. Passing `--purge` without `--force` still prompts for confirmation first.
- **Active sessions and multiple versions:** Deleting an agent removes all its versions and ends active sessions. Because `azd down` is about to delete the entire Foundry project anyway, `azd` proceeds rather than leaving orphaned Entra identities behind.
- **Teardown is never blocked:** If agent cleanup is skipped or fails, `azd` always continues deleting the Azure infrastructure so customers can reliably stop Azure billing.
- **Reused projects stay safe by default:** In Phase 1, `azd down` never automatically removes agents from a Foundry project it is preserving, avoiding accidental deletion of shared or pre-existing agents.

## What remains outside `azd` (platform limitations)

Even when `azd` deletes an agent through Foundry before tearing down the project, three behaviors remain controlled by the Foundry and Microsoft Entra platforms:

- **Identity blueprints may still stay behind:** Deleting an agent through Foundry removes its **agent instance identity**, but its **identity blueprint** (and blueprint service principal) can remain until Foundry enables automatic blueprint cascade deletion for the subscription.
- **30-day Entra recovery window (`--purge`):** Microsoft Entra soft-deletes agent identities into a [30-day recovery window](https://learn.microsoft.com/en-us/entra/agent-id/concept-agent-identity-deletion) rather than permanently purging them immediately. `azd down --purge` will not promise immediate permanent identity deletion or instant Entra quota release.
- **Teardown outside `azd`:** Deleting a Foundry project or resource group through the Azure Portal, Azure CLI, or raw Bicep/Terraform will continue leaving identities behind until Foundry enables service-side cleanup on project deletion.

## Customer guidance today

- **Is it safe to delete leftover Entra identities manually?**
  - **Yes**, once the agent and its Foundry project have been deleted and no other agent shares that identity or blueprint.
  - **Wait**, if you reused an existing Foundry project where the agent is still running.
- **How to avoid orphaned identities today (and for Phase 2 setups):**
  - Run `azd ai agent delete <name> --force` while the Foundry project is still live, then run `azd down`.

## Decisions needed for PM sign-off

1. **Two-phase rollout:** Approve covering `microsoft.foundry` projects (default `azd ai agent init` and `--infra=bicep`) in Phase 1, and deferring custom `bicep` and `terraform` projects (including `--infra=terraform`) to Phase 2 or Foundry service-side cleanup.
2. **Minimum `azd` CLI version:** Approve requiring customers to upgrade to a minimum `azd` CLI version so teardown warnings and post-teardown cleanup work reliably.
3. **Reused projects:** Confirm keeping agents untouched with a clear manual cleanup hint in Phase 1, rather than prompting to delete agents inside a preserved project.
4. **External messaging on platform gaps:** Confirm communicating clearly in [#10964](https://github.com/Azure/azure-dev/issues/10964) and docs that Phase 1 cleans up agent **instance identities** (into Entra's 30-day deleted items window), while **blueprints** and non-`azd` deletions still depend on Foundry service-side rollout.
