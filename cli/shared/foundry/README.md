# Shared Foundry module

```go
module github.com/azure/azure-dev/cli/shared/foundry
```

This independently versioned Go library is a build-time dependency for Foundry
extensions. It is not an azd extension or gRPC capability and has no registry
entry. Its `go.mod`, implementation, and transitive build graph must not require
or import `github.com/azure/azure-dev/cli/azd` or extension-internal packages.

## Packages

- **`access/`**: ARM-first Foundry project data-plane access preparation, role
  equivalence inspection (`Foundry User`, `Cognitive Services User`,
  `Foundry Project Manager`, `Foundry Owner`), general ARM role inspection and
  idempotent assignment (`HasAnyRoleAssignment`, `AssignRole`), deterministic
  UUIDv5 `RoleAssignmentName` generation, 15-second initial settling, bounded
  propagation/sync polling (`Ensure[T]`, `PollReadiness`), and sanitized write
  error remediation (`WriteError`).
- **`agents/`**: Foundry project data-plane agent discovery and deletion.
  Supports opaque list pagination, Digital Worker classification, stable
  voice-first deletion ordering, and explicit 404 detection. It does not call
  Microsoft Graph or claim that agent deletion has finished identity cleanup.
- **`ferrors/`**: Module-owned typed errors (`*ferrors.Error`, `Category`,
  `CodeAuthFailed`, `CodeAgentPolicyBlocked`, `CodeAgentKindBlockedByPolicy`,
  `CodeContainerImageBlockedByPolicy`, `CodeModelBlockedByPolicy`,
  `CodeToolBlockedByPolicy`, `CodeToolboxBlockedByPolicy`) that extensions
  translate into their local `exterrors` or `azdext.LocalError` /
  `azdext.ServiceError` representation at the extension boundary.
- **`filerefs/`**: Handle-confined (`os.Root`) project file reading and
  recursive `$ref` YAML/JSON include resolution (`Open`, `Root`, `Document`,
  `Resolve`, `WithPathKeys`) with shallow sibling overlays, per-file path
  rebasing, canonical cycle detection, depth/fan-out/byte budgets, and
  credential/path-redacted `*ferrors.Error` reporting.
- **`policy/`**: Best-effort, fail-open Azure Policy preflight and runtime
  evaluation for Microsoft Foundry agents, hosted container images/registries,
  models/deployments (`evaluateDeploymentPolicies`), and tools across Foundry
  extensions, including Resource Graph inventory loading, caching, Foundry
  Govern deep-link construction, and credential-safe data-plane 403 policy error
  classification.
- **`telemetry/`**: Best-effort reporting for extension-owned usage events.
  The reporter applies a one-second default timeout, copies attributes before
  sending, and never retries or logs attribute values or raw transport errors.

## Agent teardown integration

Create `agents.NewClient(endpoint, credential, nil)` for a project endpoint.
Use `ListAll` to collect the entire inventory before making any deletion, and
`DeletionOrder` to put voice agents before the hosted agents they may depend on.
Call `Get` with `GetOptions{IncludeDigitalWorker: true}` when deciding whether
an agent is safe to delete: an absent `digital_worker_type` on a list page does
not prove that the agent is not a Digital Worker. Call `Delete` with `force=true`
when teardown must end active sessions for hosted agents; `force` has no effect
on other agent kinds. A final 404 can be treated as idempotent with `IsNotFound`,
even when its response body cannot be read or a caller policy returns an error
after receiving it. An explicit `*azcore.ResponseError` from a caller policy
takes precedence over a captured 404. Generic caller policy errors are preserved.
Returned service errors retain HTTP status, safe error codes, and headers but
omit raw response bodies. Caller-supplied response errors are also sanitized:
status, error code, and headers remain available, but raw bodies are omitted
from errors and SDK logs. `errors.Is` can still match the original error.
Caller policies must not log or embed bodies in their own errors. Error codes
can come from the `x-ms-error-code` header or a readable JSON/XML response
body. After a successful operation, callers can use `policy.WithCaptureResponse`
and `runtime.Payload` to reread the response body.
The caller owns project selection, shared-blueprint safety,
warnings, and any context deadline. The module does not directly delete
identities or wait for Foundry's asynchronous identity cleanup.

## Telemetry integration

The caller supplies a `telemetry.SendFunc` that forwards the event using its
transport and honors context cancellation. The azd adapter owns the conversion
to the host request and should treat a normal host rejection as a successful
send, not as a transport error. azd still owns host admission, field
classification, and privacy review. Keep product event builders and their
static attribute keys in the extension that owns them.

To preserve azd debug diagnostics, log the event name and bounded gRPC status
code inside the adapter's `SendFunc` and leave `Options.Debug` unset to avoid
duplicate logs. Do not log attribute values or raw transport errors.

When migrating from the legacy azd reporter, wait for a released shared module
tag containing `telemetry/` before updating consumers. Preserve the existing
azd SDK API for consumers that still import it and verify that the core
governance scanner recognizes the payload type used by migrated extensions.

## Versioning and release

The API starts at **v0.x**. Record breaking changes explicitly in release notes;
consumers pin exact released versions. Release independently from azd core and
extension binaries using `cli/shared/foundry/v0.x.y` tags. See
[RELEASING.md](RELEASING.md).

## Development

From `cli/shared/foundry`, independent of the core and extension workspaces:

```sh
GOWORK=off go mod download
GOWORK=off go build ./...
GOWORK=off go test ./... -count=1
GOWORK=off go test -race ./... -count=1  # requires a supported CGO toolchain
GOWORK=off go vet ./...
python eng/check-boundaries.py
```
