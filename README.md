# fleet

Harness-agnostic scheduler, runner, dashboard, and messaging daemon for `claude`, `codex`, `agy`, and shell-script automations.

`fleet` runs as a single user-level Rust binary (`launchd` LaunchAgent on macOS) built from a parallel-first Cargo workspace (`fleet-core`, `fleet-harness`, `fleet-api`, `fleet-assets`, `fleet-store`, `fleet-telegram`, `fleet-runtime`, `fleet-web`, `fleet-cli`, and the thin `fleet` entrypoint) and composes with:

- **hallpass** for GitHub credentials, repo allowlists, signing, and policy enforcement.
- **bin/worktree** (`create-worktree-lanes`) for isolated repo lanes, port/DB isolation, landing, and merged-PR cleanup—injecting verified `worktree.env` variables into `codex` and `agy` as well as `claude`.
- **rex** for interactive terminal takeover (`fleet attach <session-id> --rex`).

## Quick start

```sh
make install           # builds release binary, installs ~/.local/bin/fleet, skills, and LaunchAgent
fleet status           # verify daemon and dashboard URL (default http://127.0.0.1:7420)
fleet open             # open the authenticated dashboard in your browser
fleet doctor           # check skills, daemon PATH, harnesses, hallpass, and Telegram
```

Remove everything with `fleet uninstall` (or `fleet uninstall --purge` to also delete `$FLEET_HOME`).

## Creating and calibrating an agent

Agents live as Markdown files with YAML frontmatter in `$FLEET_AGENTS_DIR` (default `~/.local/share/fleet/agents`, or set `agents_dir` in `$FLEET_HOME/config.toml` to point at a git repo):

```sh
fleet agent init issue-triage --template issue-triage --harness claude --repo ~/src/my-app
fleet run issue-triage --calibrate --wait
fleet agent calibrate issue-triage --apply
fleet agent enable issue-triage
```

Built-in templates: `default`, `issue-triage`, `perf-monitor`, `infra-monitor`, `retro`, `concierge`.

### One-shot schedules

```sh
fleet schedule add issue-triage --at +30m
fleet schedule add perf-monitor --at 2026-12-09T03:00:00Z
fleet schedule list
```

### Resuming and taking over sessions

```sh
fleet resume <session-id> "also add a regression test"
fleet attach <session-id>         # interactive native resume in the session's worktree
fleet attach <session-id> --rex   # open in a new Rex window
```

## Transport and capability boundaries

- **Operator socket (`$FLEET_ADMIN_SOCKET`, default `$FLEET_HOME/admin.sock`, `0600`)**: used by the operator CLI (`fleet agent`, `fleet run`, `fleet answer`, etc.).
- **Agent socket (`$FLEET_AGENT_SOCKET`, default `$FLEET_HOME/agent.sock`, `0600`)**: mounted only with agent-scoped routes and requiring `Authorization: Bearer <FLEET_RUN_TOKEN>`. Inside a session, `fleet` injects `FLEET_RUN_ID`, `FLEET_AGENT_ID`, `FLEET_AGENT_SOCKET`, and `FLEET_RUN_TOKEN`—never `FLEET_ADMIN_SOCKET`. In addition, `admin.sock` verifies the peer's kernel PGID (`LOCAL_PEERPID`) and rejects active agent sessions.
- **Localhost web dashboard (`127.0.0.1:$FLEET_PORT`, default `7420`)**: authenticated via `$FLEET_HOME/web.token` (`0600`). `fleet open` visits `/auth?token=...`, which exchanges the bearer token for a distinct `HttpOnly; SameSite=Strict` session cookie (`$FLEET_HOME/web.cookie`); API and WebSocket routes enforce token/cookie auth plus `Host`/`Origin` checks.

### Scoped agent CLI

Running agents can only call scoped verbs for their own session/agent:

- `fleet ask "<question>" --option A --option B` — sends the question to Dashboard/Telegram; waits briefly for an inline reply, otherwise parks the session in `parked` (exits `75`) and resumes automatically once answered.
- `fleet notify "<message>"` — fire-and-forget update (sessions default to silent on healthy completion).
- `fleet memory list|show|append|search` — Markdown notes shared with and editable in the dashboard (writes restricted to the agent's own notes or daily logs, plus `MEMORY.md` with `write_shared_memory`).
- `fleet metric record <name> <value> [--unit <unit>]` — time-series metrics for perf/infra charts.
- `fleet artifact add <kind> <label> <url-or-path>` — attach PRs or reports to the session.

## Telegram backend and concierge agent

Configure a bot token (stored in macOS Keychain via `Security.framework` or `$FLEET_HOME/secrets.toml` mode `0600`) locked to your numeric Telegram user ID and DM chat:

```sh
fleet telegram setup --token "<BOT_TOKEN>" --user-id <YOUR_NUMERIC_ID>
fleet install   # restarts the LaunchAgent with Telegram enabled
```

Telegram uses outbound long-polling (no inbound ports required). It supports:

- Inline keyboard buttons and reply-to-message answers for `fleet ask` (resumes the parked session automatically).
- Deterministic zero-LLM slash commands: `/status`, `/agents`, `/run <agent>`, `/pause <agent>`, `/unpause <agent>`, `/send|ask|design <agent> <brief>`, `/memory <query>`.
- Free-form messages routed to your `concierge` agent with rolling session reuse.

## Development & verification

```sh
make check     # rustfmt check + clippy (-D warnings) + cargo nextest + doctests
make crap      # cargo-llvm-cov LCOV + cargo-crap CRAP score audit
make e2e       # Playwright dashboard journeys against real fleet daemons
```

### Environment overrides (lane-friendly)

- `FLEET_HOME` (default `~/.local/share/fleet`)
- `FLEET_AGENTS_DIR` (default `$FLEET_HOME/agents`)
- `FLEET_ADMIN_SOCKET` (default `$FLEET_HOME/admin.sock`)
- `FLEET_AGENT_SOCKET` (default `$FLEET_HOME/agent.sock`)
- `FLEET_PORT` (default `7420`)

### Dashboard journey tests

`make e2e` drives the real dashboard in Chromium against a real `fleet daemon`. Each test boots its own daemon in a temp `FLEET_HOME` on a free port, with `HOME` isolated too, and seeds `script`-harness agents (plain `/bin/sh`). Every session is real (runner, SQLite, WebSocket live updates, `fleet ask` parking and resume) but finishes in milliseconds, so the suite runs in parallel in a few seconds with no retries.

- Specs live in `tests/e2e/journeys/`; the daemon harness and seeded agents are in `tests/e2e/support/fleet.js`.
- Run one file or test: `cd tests/e2e && npx playwright test decisions` or `npx playwright test -g "parked question"`.
- Point at another binary with `FLEET_BIN=/path/to/fleet`.
- Failures keep a Playwright trace, a screenshot, and the daemon log under `tests/e2e/test-results/`.
