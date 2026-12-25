# balancer

‼️ WARNING - Don't use it, it's against TOS, and I won't be responsible for ur accounts.

`balancer` is one Go binary that spreads Claude Messages traffic across several
Claude accounts and Codex Responses traffic across several ChatGPT accounts.
The two sides share a process, a listening address, one dashboard and one
admin page. Each keeps its own routing logic, state database, API keys and
admin password.

| Side | Serves | Guide | Routing rules |
| --- | --- | --- | --- |
| Claude | `/v1/messages`, `/v1/models`, speech to text | [docs/claude/README.md](docs/claude/README.md) | [docs/claude/ROUTING.md](docs/claude/ROUTING.md) |
| Codex | `/v1/responses` over HTTP and WebSocket, search, images, transcription | [docs/codex/README.md](docs/codex/README.md) | [docs/codex/ROUTING.md](docs/codex/ROUTING.md) |

## Build

```sh
git clone https://github.com/supabitapp/claude-balancer
cd claude-balancer
go build -o balancer .
```

## Commands

```sh
balancer server [flags]      # both sides on one address
balancer claude <command>    # server, accounts, keys, settings, admin
balancer codex <command>     # server, accounts, keys, settings, admin
balancer version
```

`balancer claude server` and `balancer codex server` run one side alone, with
its terminal dashboard. Every other command manages that side's accounts, keys
and settings, and is described in the side's guide.

## Serve both sides

Give each side an API key and an account first:

```sh
balancer claude keys add my-laptop
balancer claude accounts add
balancer codex keys add my-laptop
balancer codex accounts add
```

Then start the server and name the hosts that belong to one side:

```sh
balancer server -addr 127.0.0.1:8317 -claude-host claude.example.com
```

The server picks a side for each request by its `Host` header. A side with
hosts answers only those hosts. The side left without hosts answers every other
request, so in the example Codex answers `127.0.0.1:8317`. With hosts on both
sides, any other host gets `421 Misdirected Request`. Leaving both sides
without hosts is an error.

A path under `/side/claude/` or `/side/codex/` reaches that side on every host
a side answers, whatever the `Host` header says:

```sh
curl http://127.0.0.1:8317/side/claude/stats
curl http://127.0.0.1:8317/side/codex/stats
```

### Dashboard and admin

`/dashboard` and `/admin` show both sides on one page. The side that owns the
host comes first. `/side/claude/admin` and `/side/codex/admin` are the same
page with that side first.

One sign-in opens both sides when they share an admin password, and one
sign-out closes both. Set the password on each side:

```sh
balancer claude admin password
balancer codex admin password
```

A side with a different password shows as locked on the page, with a link to
its own sign-in. A side with no password shows a notice without a link.

The server starts answering once both sides are ready. It exits if either side
fails to start, for example when a side has no API key and `-no-auth` is not
set.

| Flag | Default | Usage |
| --- | --- | --- |
| `-addr` | `127.0.0.1:8317` | Address to listen on. A socket passed by systemd takes precedence. |
| `-claude-host`, `-codex-host` | none | Comma-separated hostnames the side answers, without ports. A request matches on any port and in any letter case. |
| `-claude-state`, `-codex-state` | `~/.claude-balancer/state.db`, `~/.codex-balancer/state.db` | The side's state database. |
| `-claude-log-file`, `-codex-log-file` | `server.log` in the side's default state directory | The side's log file. An empty value disables file logging. |
| `-claude-upstream`, `-codex-upstream` | `https://api.anthropic.com`, `https://chatgpt.com/backend-api/codex` | The side's upstream base URL. |
| `-json` | off | Format logs as JSON. Applies to both sides. |
| `-otel` | off | Export OpenTelemetry traces. Applies to both sides. |
| `-poll` | `10m` | How often to refresh account limits. `0` turns it off. Applies to both sides. |
| `-no-auth` | off | Serve without API keys. Applies to both sides. |

Logs go to stderr and to each side's log file.

## State

Each side stores accounts, OAuth tokens, API key secrets, route ownership and
usage history in its own SQLite database. Keep both files and their backups
private. One side cannot open the other's database.

An account must live in one running balancer at a time. Both providers rotate
refresh tokens, so a second balancer holding a copy of the same account loses
its sign-in at the next refresh. To move a side to another machine, stop the
old server, copy the database with its `-wal` and `-shm` files, then start the
new server.

## Deployment

Every push to `main` runs `scripts/verify`, then connects to the deployment
host over SSH and runs `/usr/local/bin/deploy-balancer`
(`.github/workflows/deploy.yml`). The workflow reads `DEPLOY_HOST`,
`DEPLOY_USER`, `DEPLOY_PORT`, `DEPLOY_SSH_KEY` and `DEPLOY_KNOWN_HOSTS` from
the `production` environment.

`deploy/deploy-balancer` runs on the host. It fast-forwards a clean checkout,
builds the binary, installs it with the units in `deploy/`, restarts the
service when the revision changed, and fails unless `/stats` answers within
60 attempts. `balancer.socket` holds port 8000 across restarts, so connections that
arrive during a restart wait for the new process.

`balancer.service` reads host flags from `~/.config/balancer/env`, which stays
out of the repository. The service does not start without this file.

```sh
BALANCER_SERVER_FLAGS=-claude-host claude.example.com
```

Leave one side without hosts on the deployment host. The deploy script checks
`/stats` on `127.0.0.1:8000`, which only that side answers.

### First install on a host

The host needs Go, `git`, passwordless `sudo`, and a lingering systemd user
session. The script's defaults assume the `exedev` user. Each `BALANCER_*`
variable at the top of `deploy/deploy-balancer` overrides one path or name.

1. Clone this repository to `~/balancer`.
2. Write `~/.config/balancer/env` as shown above.
3. Give each side an API key with `balancer claude keys add` and
   `balancer codex keys add`, or copy its state database into place. The
   service does not start while a side has no key.
4. Run `~/balancer/deploy/deploy-balancer`. It builds and installs the binary,
   the units and itself as `/usr/local/bin/deploy-balancer`, then starts the
   service.

To deploy a branch other than `main`, check it out and set `BALANCER_BRANCH` to
its name for that run.

Do not commit API keys, OAuth tokens, SSH keys, deployment hosts or database
backups.

## Development

```sh
./scripts/verify
```

This runs `go vet`, the race-enabled test suite and a trimmed production build.
