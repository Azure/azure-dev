# vs-server authentication migration

`azd vs-server` now requires every client connection to be authenticated. This is a
**breaking change** for any client that hosts `azd vs-server`, including Visual Studio.
Clients that don't send the token can't connect.

## Why

`azd vs-server` listens on a loopback port. Loopback sockets have no per-user access
control, so any process on the machine, including processes owned by other users on a
shared machine, could connect and call methods that build and run projects or deploy to
Azure as the user who started the server. The server now issues a per-process secret and
rejects connections that don't present it. This matches the pattern azd already uses for
[external authentication](external-authentication.md) and
[external prompting](external-prompting.md), where a key blocks other clients on the same
machine.

## What changed

1. When the server starts, it generates a random token (128 bits from a cryptographically
   secure source) and includes it as `authToken` in the startup JSON line it writes to
   stdout:

   ```json
   {"port":62222,"pid":71720,"authToken":"P7QK3ZB5WJ2X4N6M5R2T5V7Y3A","azd":{"version":"1.x.y","commit":"..."}}
   ```

   When the server is started with `--use-tls`, `certificateBytes` is also present, as
   before.

2. Every HTTP request to the server, including the WebSocket upgrade for
   `/ServerService/v1.0`, `/EnvironmentService/v1.0`, `/AspireService/v1.0`, and
   `/TestDebugService/v1.0`, must include this header:

   ```text
   Authorization: Bearer <authToken>
   ```

   The scheme name is case-insensitive; the token is compared exactly.

3. Requests with a missing, malformed, or incorrect header are rejected with
   `401 Unauthorized` and `WWW-Authenticate: Bearer` before the WebSocket upgrade. No
   JSON-RPC method can be reached without the token.

The JSON-RPC methods, their parameters, and session handling are unchanged.

## Migrating a client

1. Start `azd vs-server` as before and read the first line of its stdout.
2. Parse `authToken` from that line alongside `port`, `pid`, and `certificateBytes`.
3. Set the `Authorization` header on every WebSocket connection before connecting.

### .NET example (`ClientWebSocket` and StreamJsonRpc)

```csharp
// serverInfo is the JSON line read from azd's stdout (a JsonElement).
// Older azd versions don't emit authToken; see "Compatibility and rollout".
string? authToken = serverInfo.TryGetProperty("authToken", out JsonElement tokenElement)
    ? tokenElement.GetString()
    : null;

async Task<ClientWebSocket> ConnectAsync(Uri endpoint, CancellationToken cancellationToken)
{
    var socket = new ClientWebSocket();
    if (!string.IsNullOrEmpty(authToken))
    {
        socket.Options.SetRequestHeader("Authorization", $"Bearer {authToken}");
    }
    // When using --use-tls, keep validating the certificate from certificateBytes as before.
    socket.Options.RemoteCertificateValidationCallback = ValidateServerCertificate;
    await socket.ConnectAsync(endpoint, cancellationToken);
    return socket;
}

var serverService = JsonRpc.Attach<IServerService>(
    new WebSocketMessageHandler(await ConnectAsync(new Uri($"{host}/ServerService/v1.0"), ct)));
var environmentService = JsonRpc.Attach<IEnvironmentService>(
    new WebSocketMessageHandler(await ConnectAsync(new Uri($"{host}/EnvironmentService/v1.0"), ct)));
var aspireService = JsonRpc.Attach<IAspireService>(
    new WebSocketMessageHandler(await ConnectAsync(new Uri($"{host}/AspireService/v1.0"), ct)));
```

A rejected connection surfaces as a `WebSocketException` from `ConnectAsync`. With
.NET 7 or later, set `socket.Options.CollectHttpResponseDetails = true` to inspect
`socket.HttpStatusCode` (`401`).

## Handling the token

- Treat `authToken` as a credential. Keep it in memory only. Don't log it, write it to
  disk, put it in telemetry, or pass it on a command line or in environment variables of
  child processes.
- The functional test passes the token to its child `dotnet test` process through
  `AUTH_TOKEN` as test-only plumbing. Do not copy this hand-off in a client; keep the token
  in memory and follow the .NET example above.
- The token is valid only for the lifetime of the process that issued it. Each
  `azd vs-server` start issues a new token, so read it again after every restart.
- Read the startup line from the redirected stdout pipe that your process owns. Other
  users can't read that pipe.
- Start the server with `--use-tls` and validate the server certificate against
  `certificateBytes` (certificate pinning). Without TLS, the token is sent in plaintext on
  each loopback WebSocket handshake. Anyone who can capture loopback traffic could reuse
  it until the server exits. On Windows, capturing loopback traffic usually requires
  administrator rights, but TLS removes that exposure entirely.

## Compatibility and rollout

- **New azd with an old client:** the client can't connect (`401`). Ship the client update
  before, or together with, the azd version that includes this change.
- **New client with an old azd:** older azd versions don't emit `authToken`, so read it
  with `TryGetProperty` (as in the example) and connect without the header when it's
  missing. Older azd versions ignore the `Authorization` header and are still exposed to
  the local-access issue described above. Clients that bundle azd should update the
  bundled copy. Clients that use an installed azd should consider requiring a minimum azd
  version instead: treat a missing `authToken` as an error and ask the user to update azd.
- There is no opt-out flag or environment variable. Authentication is always required.

## Verifying a client

1. Start `azd vs-server` and confirm the startup line contains `authToken`.
2. Connect without the header and confirm the upgrade fails with `401`.
3. Connect with `Authorization: Bearer <authToken>`, call
   `ServerService.InitializeAsync`, and confirm a session is returned.

The functional tests in `cli/azd/test/functional/vs_server_test.go` and the .NET test client
in `cli/azd/test/functional/testdata/vs-server/tests/TestBase.cs` are test-only examples.
For client implementations, use the in-memory token-handling pattern shown above.
