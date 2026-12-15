# Long-running agent invocation primitives

## Status

- **PRD:** [GitHub issue #9676](https://github.com/Azure/azure-dev/issues/9676)
- **Component:** `cli/azd/extensions/azure.ai.agents`
- **Feature status:** Generally available (CLI capability; no preview opt-in)

`invoke --long-running`, `invoke --no-wait`, and the `invocations` group are
available unconditionally and always visible in help. Service, protocol,
subscription, and regional availability requirements and the restrictions below
are unchanged.

## Goal

Expose orthogonal primitives for creating and managing agent work without adding a new CLI resource noun for every protocol. `invoke` creates work; the single `invocations` command group shows, follows, and cancels it. Each protocol implementation maps these operations to its service APIs. The CLI does not impose concurrency or steering policy.

“Invocation” in the command group is the noun form of `invoke`. It is not limited to the wire protocol named `invocations`.

## Public CLI contract

The following is the target contract after both PRs. PR #9900 implements the shared group and Responses operations; Invocations-protocol show/cancel and persistence arrive in PR #9901.

```bash
# Create and wait, using the selected agent's protocol
azd ai agent invoke "message"

# Responses protocol: continue service-side execution after disconnection;
# remain attached until completion or disconnection
azd ai agent invoke "message" --long-running

# Return after receiving the service-assigned ID
azd ai agent invoke "message" --long-running --no-wait

# Manage current work using the selected agent's protocol
azd ai agent invocations show
azd ai agent invocations follow
azd ai agent invocations cancel

# Explicit protocol and service-assigned ID
azd ai agent invocations show --protocol responses --id <response-id>
azd ai agent invocations follow --protocol responses --id <response-id>
azd ai agent invocations cancel --protocol responses --id <response-id>

azd ai agent invoke "message" --protocol invocations
azd ai agent invocations show --protocol invocations --id <invocation-id>
azd ai agent invocations cancel --protocol invocations --id <invocation-id>
```

The Invocations-protocol lifecycle commands preserve the existing synchronous, SSE, raw, and `202 Accepted` polling behavior on create. Creation captures the ID from `x-agent-invocation-id`, or from the `invocation_id` property of a `202 Accepted` body. The body is preserved for the existing polling and raw-output handlers. Show and cancel use the resolved endpoint/API version, without inheriting session context from the create.

### Protocol selection

- `--protocol` selects the protocol explicitly, using the same values as `invoke` (`responses`, `invocations`, and `a2a`). Recognition of a protocol does not imply lifecycle support.
- With `--agent-endpoint`, derive the protocol and target agent from the URL. Reject conflicting `--protocol` or `--agent-name` options.
- Otherwise infer the protocol from the selected agent, using the existing invoke resolution rules. Multi-protocol agents require explicit selection; do not guess from a resource ID.
- `--agent-name` selects an agent in a multi-agent project, following the existing `sessions` command convention.
- Resolve the protocol before looking up the current ID. Unsupported operations fail before lifecycle requests or session/conversation creation.

### Operation support

| Operation | Responses protocol | Invocations protocol |
| --- | --- | --- |
| `invoke` | Responses create | Existing sync/SSE/LRO handling |
| `invoke --long-running` | Supported | Unsupported |
| `invocations show` | Snapshot GET | One-shot GET (PR #9901) |
| `invocations follow` | One streaming GET, replay from the beginning | Unsupported |
| `invocations cancel` | Cancel POST | Cancel POST, if the agent implements it (PR #9901) |

This table describes CLI support, not a guarantee that every deployed agent implements an endpoint. The supplied Invocations reference agent currently returns `cancel_invocation not implemented`; the CLI surfaces that service failure.

A2A, Activity, WebSocket, and voice lifecycle support is not part of this change. Future protocols can implement suitable operations in the shared group without introducing new nouns. Do not invent show/follow/cancel semantics for protocols lacking the corresponding service contract.

## Execution and waiting are independent

`--long-running` requests that service-side work continue if the client disconnects. It does not imply a minimum duration, checkpoint recovery, crash recovery, or automatic reconnection. With Responses it sends `store=true` and `background=true`; the service property remains named `background`.

`--no-wait` controls when the CLI returns. It requires `--long-running`, reads through the first complete event containing the Response ID, saves the ID when local state is available, and detaches without rendering subsequent events. A save failure is reported with the ID rather than silently claiming the current selection was saved.

Without `--no-wait`, the command remains attached until completion or disconnection. It never retries the creating POST. After disconnection, users can run `invocations follow` to replay available output from the beginning.

`--long-running` is remote Responses-only for now. It rejects explicit total `--timeout` and `--output raw`. Normal foreground raw output is unchanged; current-ID extraction is not guaranteed in that raw path.

## Service behavior and steering

### Responses

- `POST /responses` creates a Response from supplied input.
- `background` determines whether service-side work continues after disconnection.
- The same `conversation.id` preserves history. With active work and agent steering support, another POST can steer it. Repeated steering inputs are valid; later input supersedes earlier input.
- Steering works across both foreground and background execution modes.
- Without steering support, the service and agent determine how concurrent Responses are handled.
- `GET /responses/{id}` returns a snapshot.
- `GET /responses/{id}?stream=true` replays buffered events and follows new events. The tested service supports this only for Responses created with `background=true`, including completed ones.
- `POST /responses/{id}/cancel` requests cancellation without stopping the hosted session.

### Invocations

- `POST /invocations` creates an Invocation.
- `GET /invocations/{id}` retrieves it.
- `POST /invocations/{id}/cancel` requests cancellation, subject to agent support.

azd never checks the previous Response status before creating new work, and never rejects new input merely because a Response is active. Existing session/conversation reuse remains unchanged. There is no separate steering command or flag.

## Current selection and persistence

`--id` is the service-assigned ID for the selected protocol. If omitted, use that protocol's current ID for the agent. Explicit show/follow/cancel never changes the current selection.

The latest identified foreground or long-running Responses create saves its Response ID. Successful remote Invocations creates save IDs from the response header or accepted response body. Failed creates without an ID leave the previous selection unchanged. Normal attached execution may continue with a warning if saving the ID fails.

There is one current ID per agent context and protocol, using existing context keys. Concurrent creates may overwrite current selection; use explicit IDs when managing concurrent work.

Current IDs are stored in extension-owned state under
`$AZD_CONFIG_DIR/state/extensions/azure.ai.agents` (or `~/.azd/state/extensions/azure.ai.agents` when
`AZD_CONFIG_DIR` is unset). Each agent context has one JSON record with protocol-specific fields:

```json
{
  "version": 1,
  "agentKey": "<agent-key>",
  "response": {"responseId": "resp_123"},
  "invocation": {"invocationId": "inv_123"}
}
```

When a record is missing, the extension imports matching runtime state from azd UserConfig, then fills missing
values from the current project's `.foundry-agent.json`, if available. Existing new records always take
precedence. Legacy data is left unchanged; a per-key marker prevents repeated imports after local state is
deleted. Subsequent reads and writes use extension-owned state, not UserConfig.
If the record is written but its marker fails, the next read or update repairs the missing marker under the
same agent lock before succeeding; existing record values are preserved without re-reading legacy data.

Agent keys omit URL credentials, query strings, and fragments, so credential changes do not change the lookup
key or copy credentials into state files. Each record update and record deletion holds a cross-process lock.
Deletion does not decode the record and can remove corrupt JSON. No lifecycle status or event cursor is stored.
Session and conversation IDs may share the same per-agent record but remain independent create-time context.
Deployment metadata remains in environment configuration.

Explicit `--id` with `--agent-endpoint` works without project-backed state. Lifecycle commands must not create sessions or conversations. The current caller must provide the correct authentication and `--user-identity` when required.

Lifecycle commands do not accept `--version` or `--client-header`; both remain available on `invoke`. Use an explicit `--id` to target work saved under a different version-scoped create context. Agents that require additional custom headers for lifecycle operations are outside this command surface.

## Lifecycle behavior

### Show

One GET retrieves the current service resource. JSON is the default; `--output table` gives a summary consistent with `sessions show`. The command does not use cached status, poll, or change current selection.

### Follow

For Responses, perform exactly one `GET /responses/{id}?stream=true`, never including `starting_after`. Replay starts from the beginning on every command invocation. Do not track sequence numbers, suppress events based on sequence, retry HTTP errors, or reconnect automatically.

If the stream disconnects before a terminal event, report the ID and direct the user to run `invocations follow` again. Do not silently replace follow with a snapshot GET.

Retain SSE framing, bounded decoding, identity validation, output rendering, and terminal-event handling. Completed Responses replay and exit successfully. Failed, incomplete, and cancelled outcomes retain their existing error behavior.

### Cancel

Call the protocol's cancel endpoint for the explicit or current ID, without changing current selection or stopping the session. If cancellation is rejected, one GET may confirm that work is already terminal; then report that state and succeed. Otherwise preserve the cancellation failure. Do not treat a missing cancel implementation as successful cancellation of active work.

## Code organization

Within `internal/cmd/`:

- `invoke.go`: common invoke command, flags, context, dispatch, and existing protocol invoke implementations.
- `invocations.go`: shared lifecycle command group, flags, protocol/ID selection, and dispatch.
- `invoke_response.go`: Responses-specific lifecycle, identity, guidance, SSE parsing, and ID-storage helpers.
- `invoke_invocation.go`: new Invocations-protocol lifecycle and ID-storage helpers.
- `agent_endpoint.go`: shared endpoint parsing and protocol invoke URL construction.

Existing invoke and polling implementations stay in `invoke.go` to minimize review-only diff. New protocol-specific code goes in `invoke_<protocol>.go`. Responses parser and store helpers are consolidated in `invoke_response.go`, with their tests in `invoke_response_test.go`.

No `responses` command group or separate `responses.go` remains. No generic capability framework is required; explicit protocol dispatch is sufficient.

## Validation and delivery

1. **PR #9900:** shared `invocations show|follow|cancel` commands with Responses support, `--long-running`, and removal of the superseded background/cursor implementation from #9703.
2. **PR #9901:** add Invocations-protocol show/cancel and current-ID storage to that same command group, preserving existing create execution.

Test protocol selection (explicit, endpoint-derived, inferred, and ambiguous), unsupported operations, long-running/no-wait rules, explicit/current ID selection, no current-state mutation by lifecycle operations, HTTP methods/headers/paths, full replay without retries, terminal-cancel fallback, JSON/table output, and existing invoke regressions. Validate the full extension and use focused race tests for new coverage.
