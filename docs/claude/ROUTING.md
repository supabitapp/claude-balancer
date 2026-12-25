# Routing and account safety

`claude-balancer` treats an account switch as a retry of the same request, not
as a second independent generation. The router therefore separates selecting
an account, accepting a request, and committing streamed output. A route can
move while those first two stages are still reversible; it must stay on the
same account after account-bound work has been sent.

## Account selection

Each account has a routing mode (`normal`, `priority`, or `paused`), a
credential state, model-level cooldowns, and the latest five-hour, seven-day,
and Fable-specific seven-day usage windows. Selection removes paused,
reauthentication-required, cooldown, and exhausted accounts before comparing
priority and available capacity. Fable requests also skip an account whose
Fable-scoped window is exhausted. A new conversation goes, in order, to:

1. An account in `priority` mode.
2. An account whose quota is about to expire: a banked reset that expires, or a
   weekly window that resets with capacity left, within 24 hours. The earliest
   expiry goes first.
3. The account with the lowest peak usage across its five-hour and seven-day
   windows, and also its Fable window for Fable requests. Accounts within one
   point of the lowest take turns by least recent use.

Usage comes from the account poll and from the
`anthropic-ratelimit-unified-{5h,7d,7d_oi}-utilization` and `-reset` headers on
every Claude response, so selection sees each turn's usage without waiting for
the next poll. `7d_oi` updates the Fable window only on Fable responses.

Included quota is preferred. A positive
credit balance can be used only when no eligible account has included quota and
spend limits allow it.

Accounts without a Claude subscription are shown on the dashboard but never
routed. The plan poll marks an account `free` when its OAuth profile reports
neither Max nor Pro and an organization type other than `claude_max`,
`claude_pro`, `claude_team`, or `claude_enterprise`. A profile without an
organization type is never classified as free. Otherwise the plan is the
profile's rate-limit tier. Pro and free accounts share the tier
`default_claude_ai`, so a Pro account takes its organization type,
`claude_pro`, instead.

The established owner of a conversation outranks account priority. The affinity
key combines provider, model, session ID, and agent ID. The router reads these
values from `X-Claude-Code-Session-Id`, `X-Claude-Code-Agent-Id`, and the request
metadata `user_id.session_id` and `parent_session_id`. A request without an
established owner can use the normal weighted selection; a request with an
owner remains there while that owner is healthy.

A route claim is provisional until the upstream accepts the request. The local
claim is released when setup fails before any upstream write. Durable ownership
and retry barriers are written to SQLite after acceptance so another process
sharing the database can preserve the same owner.

## When an account switch is safe

A switch is safe only when all of the following hold:

1. The previous account has not accepted the request or emitted a response.
2. The full message history is available to replay and does not contain
   account-bound encrypted state that the replacement cannot read.
3. The failure is retryable and the request has not already produced downstream
   output.

The router may retry setup failures, credential refresh failures, and a
pre-acceptance rate limit on another eligible account. It does not resend a
request after streamed output, `message_start`, or an accepted response has
reached the client. It does not move a healthy established conversation merely
because another account has a higher priority.

If the owner is unavailable before acceptance and the request is portable, the
router makes one bounded retry on another account. Once the replacement emits
`message_start`, ownership is persisted to that account. If no safe replacement
exists, the original upstream error is returned with a local retry hint.

## Limits and cooldowns

The upstream error determines the scope of a cooldown:

- A model-level `429` cools down that model on the account.
- Claude's five-hour or seven-day usage limit cools down the credential across
  models until the advertised reset time.
- Claude's Fable-scoped seven-day limit only blocks Fable model requests; other
  models can continue using the account while that window is exhausted.
- A temporary upstream transport failure is request-scoped and does not poison
  an account.
- Invalid input, permission errors, and other request-scoped failures are
  returned as-is. They do not rotate accounts or poison a pool.

`401` starts a credential refresh. A successful refresh retries the setup once.
An `invalid_grant` or otherwise terminal refresh result marks the account for
reauthentication and removes it from selection until the `/accounts` flow
completes.

Claude ends every sign-in at a time fixed when the sign-in is granted. A
refresh does not move that time. Once it passes, the next refresh fails with
`invalid_grant` and the description `Refresh token expired`. The balancer
records the time Claude reports at sign-in, or 30 days when Claude reports
none. That time is the latest possible end, and Claude can end the sign-in up
to three days earlier. The dashboard shows the resulting range in the status
tooltip and warns in the account row from seven days before the earliest end.
`/stats` reports the latest end as `login_expires_at`. An account that signed
in before the balancer recorded this shows no time until it signs in again.

`Retry-After` is treated as a local hint and is clamped to a safe minimum before
it is exposed to clients. The router never sleeps a request for an unbounded
period and never turns a client cancellation into an account penalty.

An Anthropic overload moves to another account like other transient failures.
That covers a `529` response and an `overloaded_error` as the first event of a
stream. When no account is left, the client receives `503` with
`x-should-retry: true` and error type `api_error`. The original type and status
are in `upstream_type` and `upstream_status`. Claude Code stops after three
overload errors on Opus requests sent through a gateway, but it retries other
5xx responses with its normal backoff. This mapping lets it outlast a longer
overload. An overload after streamed output stays in the stream unchanged.
Claude Code retries a stream error that has no HTTP status only when it is
typed as an overload.

## Model access

Plans differ in which models they include. A Pro account reports no Fable
window, and Claude can refuse a model on one account that another account
serves. Claude refuses a model in three ways:

- `404` with type `not_found_error` and `model:` in the message.
- `403` with type `permission_error` and `model:` in the message.
- `429` with `error.details.error_code` set to `credits_required`, when neither
  the five-hour nor the seven-day window is rejected.

A refusal moves the request to the next account without spending the failover
budget, and that account is skipped for that model for one hour. Its other
models keep routing. The dashboard records a `model unavailable` event.

The client receives Claude's refusal unchanged only when every account that is
not paused or waiting for sign-in has refused the model. While an account that
has not refused is waiting for a limit, the client receives a retryable error
instead. Later requests in the same hour send one request to an account that
refused, so the answer stays Claude's own. An account that serves the model
again is cleared at once.

## Fast mode

Claude Code requests fast mode with `"speed": "fast"`. Subscription accounts
pay for fast mode only from usage credits, so a fast request goes only to an
account that can spend them.

- The hourly usage poll reads `extra_usage`. An account with usage credits off,
  or at its spend limit, is skipped for fast requests. An account the poll has
  not described yet is tried.
- A fast request that the upstream refuses blocks fast mode on that account
  until `Retry-After`, or for one hour. Refusals are a `429` that is not a
  five-hour or seven-day rejection, and a `400` saying fast mode is not enabled.
  The account still serves standard requests, and its models are not cooled.
  The request moves to the next account without spending the failover budget.
- When no account can serve fast mode, the balancer answers `429` with a
  `Retry-After` of at least 20 seconds and no overage headers. Claude Code then
  retries that turn at standard speed and offers fast mode again later.
  Forwarding the upstream refusal instead would make Claude Code turn fast mode
  off until it signs in again.
- Fast and standard turns of one conversation keep separate owners, because the
  two speeds do not share a prompt cache. A fast turn prefers the fast owner,
  then the standard owner.
- `balancer claude settings set fast-mode off` removes `speed` and the
  `fast-mode-2026-02-01` beta from every request. `default` forwards them.

## Streaming and reconnects

The Messages API stream is committed when the upstream sends `message_start` or
another response event that proves the request was accepted. Before that point,
a dropped connection can be retried if the request is portable. After that point,
the balancer closes the downstream stream with a typed transport error; the
client owns reconnect and replay policy.

A reconnect carrying the same session and agent affinity keeps the established
owner. A request carrying an account-bound turn token or encrypted content is
never replayed to an account that did not issue it. A reconnect with complete
portable messages may use the bounded replacement path when the original owner
is unavailable before acceptance.

## HTTP behavior

`POST /v1/messages` is the canonical route. `POST /messages` is an alias for
clients whose configured base URL already includes `/v1`. The balancer supports
streaming and non-streaming Messages API requests and rejects unsupported
methods before account selection. It forwards the selected account's
`anthropic-version` and approved Claude headers while removing client
credentials, cookies, and connection-specific headers.

A successful upstream response does not imply that the client consumed all of
the output. Logs distinguish upstream acceptance, downstream writes, and final
completion. Usage is recorded only when the upstream provides it; missing or
partial usage is not invented.

## Speech to text

`GET /api/ws/speech_to_text/voice_stream` is a WebSocket relay to Claude's
speech-to-text service. It authenticates with the client API key, then picks an
account with fresh placement. Dictation sessions are short and stateless, so
there is no conversation affinity. The balancer refreshes the account's
claude.ai OAuth token first if it is near expiry. If that refresh fails, it
still dials with the current token, which may remain valid for a few minutes.
It then opens the upstream socket before it upgrades the client.

The upstream URL keeps only the `encoding`, `sample_rate`, `channels`,
`endpointing_ms`, `utterance_end_ms`, `language`, `use_conversation_engine`, and
`forward_interims` query parameters. The upstream request carries the account's
`Authorization` header plus the client's `User-Agent`, `x-app`,
`anthropic-client-platform`, and `x-config-keyterms` headers. Nothing else is
forwarded. The balancer rejects `x-config-keyterms` with `400` unless it is
printable ASCII of at most 1024 characters and 50 terms.

Because the client has not been upgraded yet, a rejected upstream handshake can
move to another account:

- A `401` refreshes the account once and retries the same account. If it is
  rejected again, the next account is tried.
- A `429` moves to the next account. A credential-wide five-hour or seven-day
  rejection also cools the account down, as it does for Messages.
- Any other rejection, and the last rejection after three accounts, is returned
  to the client as an HTTP error with the upstream status and `Retry-After`.

Once the client is upgraded, the account is fixed for the session and there is
no failover. Frames pass through unchanged in both directions, and each side's
close code and reason are forwarded to the other side. When the balancer ends a
session itself, it uses these close codes:

| Code | Reason |
| --- | --- |
| `1014` | upstream connection lost |
| `1009` | a frame exceeded 1 MiB |
| `1008` | speech session time limit reached (six minutes) |
| `1008` | speech session idle timeout (30 seconds without a frame) |
| `1012` | balancer shutting down (sent as soon as the server starts draining) |

Logs record the account, API key name, close side, close code, duration, and
byte counts. They never contain audio or transcript text.

## Administration

Changing an account to `paused` retires its active streams and prevents new
claims. `normal` and `priority` changes apply to the next selection without
rewriting an established owner. Removing an account retires its streams and
removes it from future claims. These operations are persisted in SQLite and are
picked up by other server processes on their settings poll.

The dashboard exposes routing reasons, prior and selected owners, cooldown
state, and accepted switches without exposing credentials. Use the admin page
for full identifiers and event metadata when diagnosing a route.
