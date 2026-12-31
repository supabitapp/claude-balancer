# claude-balancer 

‼️ WARNING - Don't use it, it's against TOS, and I won't be responsible for ur accounts.

<img width="2428" height="1122" alt="CleanShot 2026-10-15 at 23 49 01@2x" src="https://github.com/user-attachments/assets/34f61b6f-9512-41bf-9500-a355cab63065" />


`claude-balancer` is a Go proxy that shares Claude Messages API traffic across
multiple authenticated accounts. It stores account state, route ownership, API
keys, and usage history in SQLite. The dashboard uses server-rendered HTML with
HTMX and keeps the existing visual style.

## Install

```sh
go install github.com/supabitapp/claude-balancer@latest
```

The default state database is `~/.claude-balancer/state.db`. Use `-state` on
the relevant command when the database lives elsewhere.

## First run

Provision a client key. The command prints the secret once, so store it in a
password manager or another protected secret store:

```sh
claude-balancer keys add my-laptop
```

Add a Claude account from the machine running the CLI:

```sh
claude-balancer accounts add
```

The command opens Claude sign-in and listens for the OAuth callback on
`127.0.0.1:54545`. For a server without a local browser, start the server,
open `/accounts`, complete sign-in, then paste the complete localhost callback
address into the form. The authorization code is exchanged by the balancer and
the account is added to the pool.

Start the proxy:

```sh
claude-balancer server
```

The default listener is `http://127.0.0.1:8317`. A server refuses to start
without an active client key unless you explicitly pass `-no-auth` for an
isolated local process.

## Configure a client

Point an Anthropic Messages API client at the proxy and provide the provisioned
key. Both `Authorization: Bearer ...` and `x-api-key` are accepted.

```sh
export ANTHROPIC_BASE_URL="http://127.0.0.1:8317"
export ANTHROPIC_API_KEY="<server-key>"
```

Use `POST /v1/messages` for clients that expect the standard Messages API base
URL. The `/messages` alias is available for clients whose configured base URL
already includes `/v1`.

## Show account quotas in Supaterm

1. In **Settings → Providers → Usage providers**, select **Add HTTP source**.
2. Set **Endpoint URL** to `http://127.0.0.1:8317/v1/quota` if the Supaterm
   server and balancer run on the same host. Otherwise use a direct HTTPS URL
   reachable from the Supaterm server. Supaterm does not follow redirects.
3. Paste the client key alone into **Bearer token (optional)** and save.
   Leave it blank only for an isolated `-no-auth` server.
   A dedicated key from `claude-balancer keys add supaterm` can be revoked
   separately. Like any client key, it also authorizes proxy requests.

`GET /v1/quota` returns version 1 JSON for every account, including paused accounts.
Each account has a stable, opaque ID and a masked email label such as
`a***x@***.com`. When labels match, the balancer appends the first six
characters of the ID. Accounts without a usable email keep a short fingerprint label.

Supaterm shows the cached five-hour, weekly, and Fable weekly usage
percentages and any known reset times. A measured zero appears as 0% used. Unknown and expired
windows stay absent until the balancer observes fresh usage, so accounts can
appear with no windows after startup. If an account needs sign-in, polling
stops and its last readings can stay visible until their reset times.

To match a fingerprint label to a local account, take the first eight hex
digits of the SHA-256 hash of its `id` from `claude-balancer accounts list -json`.
Hash the ID exactly as shown, without quotes or a trailing newline.

Reading quotas never triggers an upstream refresh. This source provides no
admin or reset actions and does not associate accounts with a specific
Supaterm provider instance.

## HTTP routes

| Route | Purpose | Authentication |
| --- | --- | --- |
| `/dashboard` | Redacted account health, limits, traffic, and active threads | None |
| `/accounts` | Start browser-based account sign-in | None |
| `/admin` | Full account controls, API key management, and event details | Admin password |
| `/v1/messages` | Claude Messages API | Client API key |
| `/messages` | Messages API alias | Client API key |
| `/v1/messages/count_tokens` | Claude count-tokens API | Client API key |
| `/v1/models` | Models available through the account pool | Client API key |
| `/v1/quota` | Cached account usage windows for Supaterm (GET) | Client API key |
| `/api/ws/speech_to_text/voice_stream` | Claude speech-to-text WebSocket relay | Client API key |
| `/stats` | JSON account and token statistics | None |

The root path redirects to `/dashboard`. Set or reset the admin password with:

```sh
claude-balancer admin password
```

See [ADMIN.md](ADMIN.md) for password storage, session security, and dashboard
controls.

## Manage accounts and keys

```sh
claude-balancer accounts list
claude-balancer accounts mode you@example.com priority
claude-balancer accounts mode you@example.com normal
claude-balancer accounts mode you@example.com paused
claude-balancer accounts rm you@example.com

claude-balancer keys list
claude-balancer keys rm my-laptop
```

`normal` accounts participate in the standard round-robin selector. `priority`
accounts are selected before normal accounts. `paused` accounts receive no new
requests and their active connections are retired so clients can reconnect
elsewhere. Free accounts stay on the dashboard but are never routed.

## Routing behavior

The router uses these signals to keep a conversation on its selected account:

- `X-Claude-Code-Session-Id` identifies the root conversation.
- `X-Claude-Code-Agent-Id` gives a subagent its own route while inheriting the
  parent account when possible.
- `X-Claude-Code-Parent-Agent-Id` preserves nested subagent lineage.
- Claude request metadata supplies session and parent identifiers when headers
  are absent.

Route ownership is scoped by the canonical model, so different models can use
different eligible accounts for the same conversation. Thinking suffixes such
as `(high)` and numeric thinking budgets share the base model route. Route
claims are reserved before upstream execution with a SQLite compare-and-set
write. A delayed result from an older account cannot overwrite a newer
failover, and a child route cannot rewrite its parent's route.

The selector removes paused, reauthentication-required, cooling, and exhausted
accounts before applying priority and round-robin selection. Account usage is
shown separately for the five-hour window, the Fable-scoped seven-day window,
and the general seven-day window.

Retries are limited to failures that are safe to replay:

- A `401` refreshes the selected account once before another account is tried.
- A credential-wide five-hour or seven-day rejection cools the account across
  models until its reset window.
- A Fable or overage-only rejection cools only the affected model. Other models
  on the same account remain eligible.
- A fast-mode rejection blocks only fast requests on that account and moves the
  request to another account. See [ROUTING.md](ROUTING.md#fast-mode).
- A streaming request can move only before the first complete SSE data event.
  Once output is accepted, later stream errors are passed through without
  replaying the request.

Read [ROUTING.md](ROUTING.md) for the complete admission, cooldown, retry, and
conversation-affinity rules.

## Speech to text

`GET /api/ws/speech_to_text/voice_stream` relays Claude's dictation WebSocket
through a pool account. It uses the same path as Anthropic, so a client changes
only the host and sends the balancer key instead of a claude.ai token:

```text
wss://<balancer>/api/ws/speech_to_text/voice_stream?encoding=linear16&sample_rate=16000&channels=1&endpointing_ms=300&utterance_end_ms=1000&language=en&use_conversation_engine=true
Authorization: Bearer <server-key>
x-config-keyterms: Supaterm,Tailscale
```

The client sends raw PCM16 little-endian 16 kHz mono audio as binary frames,
plus `{"type":"KeepAlive"}` and `{"type":"CloseStream"}` text frames. The server
returns `TranscriptText` frames with the cumulative transcript, followed by
`TranscriptEndpoint`. Frames are relayed unchanged in both directions. Keep each
frame at or below 1 MiB. A session ends after six minutes, or after 30 seconds
without a frame in either direction.

## Observability

Run with structured logs:

```sh
claude-balancer server -no-tui -json
```

Responses include an `X-Claude-Balancer-Request-Id` header. OpenTelemetry is
optional:

```sh
OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:4318 \
  claude-balancer server -no-tui -json -otel
```

See [OBSERVABILITY.md](OBSERVABILITY.md) for trace fields, request events, and
account-switch diagnostics.

## Storage and deployment

The SQLite database contains account tokens, API key secrets, route ownership,
admin sessions, and usage history. Keep the file and its backups private. The
server should run behind HTTPS when it is reachable beyond loopback. Do not
commit API keys, OAuth tokens, SSH keys, deployment hosts, or database backups.

Every push to `main` runs `scripts/verify` and then `scripts/deploy-cubicle`
from `.github/workflows/deploy.yml`. The deploy script builds a linux/amd64
binary, uploads it to the Cubicle Box through the Cubicle API, swaps it in, and
restarts `claude-balancer.service`. It keeps the previous binary and restores it
unless the new one serves `/stats` within 30 seconds. The workflow reads the
`CUBICLE_API_KEY` (write scope) and `CUBICLE_BOX` secrets from the `production`
environment. The same variables deploy a clean local checkout.

## Development

Run the complete local verification suite:

```sh
./scripts/verify
```

This runs `go vet`, the race-enabled test suite, and a trimmed production build.
