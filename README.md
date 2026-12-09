# fleet

`fleet` is a local macOS daemon, CLI, and web dashboard that schedules and supervises coding agents across `claude`, `codex`, Antigravity `agy`, and shell scripts. Use it to run unattended automations and interactive repository handoffs on one machine, storing session state in SQLite and agent definitions and memory in local Markdown files.

## Ask your coding agent

Paste this prompt into your coding agent to inspect `fleet` against your setup before installing it:

```text
Read this repository and explain what `fleet` installs on my machine, what stays local, how it separates operator and agent permissions, and three concrete ways I could use it with my repositories and harnesses.
```

## Install and quick start

`fleet` targets macOS and runs as a user-level `launchd` service. You need Rust to build from source, `~/.local/bin` on your `PATH`, and at least one authenticated harness CLI such as `claude`, `codex`, or `agy` if you want LLM agents instead of shell scripts.

1. Clone this repository, build the release binary, install `~/.local/bin/fleet`, sync the embedded `fleet` and `fleet-run` skills into any existing `~/.claude/skills`, `~/.agents/skills`, and `~/.gemini/config/skills` directories, and start `com.fleet.daemon`:

   ```sh
   git clone https://github.com/mbriggs/fleet.git
   cd fleet
   make install
   ```

2. Confirm that the daemon is running and inspect local prerequisites such as harnesses, PATH, and optional GitHub/terminal tools:

   ```sh
   fleet status
   fleet doctor
   ```

3. Open the authenticated localhost dashboard in your browser:

   ```sh
   fleet open
   ```

4. Create a first agent from a template and run it once in the foreground against an existing git repository:

   ```sh
   fleet agent init issue-triage --template issue-triage --harness claude --repo ~/src/my-app
   fleet run issue-triage --wait
   ```

   Routine templates start with `enabled: false`, which pauses only cron scheduling. Manual `fleet run` still runs immediately and streams the session to the dashboard.

All local state lives under `$FLEET_HOME`, which defaults to `~/.local/share/fleet`. To remove the LaunchAgent, synced skills, and `~/.local/bin/fleet` while keeping `$FLEET_HOME` intact, run `fleet uninstall`. To delete `$FLEET_HOME` as well, pass `--purge`.

## Common usage

### Define, calibrate, and run agents

Each agent is a Markdown file with YAML frontmatter under `$FLEET_AGENTS_DIR`, which defaults to `$FLEET_HOME/agents`. To track your agent definitions in git, set `agents_dir` in `$FLEET_HOME/config.toml` to a repository directory.

```markdown
---
name: issue-triage
description: Triage new GitHub issues and open decision-free PRs
harness: claude
repo: ~/src/my-app
schedule: "0 */4 * * *"
delivery: pr
enabled: false
guardrails:
  max_turns: 40
  timeout_secs: 900
---

Inspect newly opened GitHub issues. Implement clear fixes in a lane and open a PR.
Call `fleet ask` before changing public APIs or making product tradeoffs.
```

Built-in templates in `crates/fleet-core/src/agent.rs` are `default`, `issue-triage`, `perf-monitor`, `infra-monitor`, `retro`, `concierge`, and `repo`. `concierge` and `repo` templates start enabled; routine templates start with `enabled: false` so you can calibrate guardrails from sample runs before enabling cron runs.

```sh
# Calibrate a scheduled agent from sample runs
fleet run issue-triage --calibrate --wait
fleet agent calibrate issue-triage --apply

# Register a repository agent and send it a handoff
fleet agent init my-repo --template repo --harness claude --repo ~/src/my-repo
fleet message my-repo "Add pagination to the events endpoint" --mode design
```

`fleet agent calibrate --apply` computes `max_turns`, `timeout_secs`, and budget guardrails from completed sample runs and updates the agent file. For `repo` agents, `fleet message` accepts `--mode send` to implement and report back, `--mode ask` for a read-only answer, or `--mode design` to agree on a plan first. For `concierge` and routine agents, `fleet message` sends a direct message in that agent's conversation thread.

### Answer questions, resume, and take over sessions

When an agent hits a judgment call, it calls `fleet ask`. If nobody answers within its short inline wait window, `fleet ask` parks the session and exits with code `75`. Answering from the dashboard, Telegram, or the CLI resumes the session automatically.

```sh
fleet questions --pending
fleet answer <question-id> "Use the existing migration path"
fleet resume <session-id> "Add a regression test for the empty case"
fleet attach <session-id>
fleet attach <session-id> --rex
```

`fleet attach` opens the underlying harness interactively in the session's working directory. Pass `--rex` to open the takeover inside a new Rex terminal window.

### Schedule one-shot runs

To trigger an agent once at a relative offset or RFC 3339 timestamp without changing its cron schedule, use `fleet schedule`:

```sh
fleet schedule add issue-triage --at +30m
fleet schedule add perf-monitor --at 2026-12-09T03:00:00Z
fleet schedule list
```

### Connect Telegram

Telegram uses outbound long-polling, so `fleet` needs no inbound ports or webhooks. `fleet telegram setup` locks traffic to your numeric Telegram user ID in a direct message chat and writes the bot token to `$FLEET_HOME/secrets.toml` with mode `0600`. If you store `op://` 1Password references in `secrets.toml`, `fleet secret sync` and `make install` cache their resolved values in macOS Keychain for offline fallback.

```sh
printf '%s' "$BOT_TOKEN" | fleet telegram setup --token-stdin --user-id 123456789
fleet restart
```

In Telegram, inline buttons and message replies answer parked `fleet ask` prompts. Free-form messages route to your `concierge` agent, while slash commands dispatch directly in the daemon without routing through an LLM:

- `/status`, `/agents`, and `/memory <query>` query local state directly.
- `/run <agent>`, `/pause <agent>`, and `/unpause <agent>` control scheduled agents.
- `/send <agent> <brief>`, `/ask <agent> <brief>`, and `/design <agent> <brief>` start repo handoffs.

### Commands available inside an agent session

Every new session receives a briefing assembled from shared memory, that agent's own notes, sibling sessions running in parallel, and that agent's last 20 conversation messages. Inside a running session, `fleet` exposes scoped verbs for that session:

- `fleet ask "<question>" --option A --option B` requests a decision from the operator.
- `fleet notify "<message>"` sends a fire-and-forget update to the dashboard and Telegram.
- `fleet memory list|show|append|search` reads and writes Markdown notes under `$FLEET_HOME/memory/` with SQLite FTS5 search.
- `fleet metric record <name> <value> --unit <unit>` records numeric time-series points that render as charts in the dashboard.
- `fleet artifact add <kind> <label> <url-or-path>` attaches pull requests or report links to the session.

## Architecture and security

`fleet` compiles into a single Rust binary from the workspace in `Cargo.toml` and embeds the unbundled HTML, CSS, and ES module dashboard from `assets/dashboard/`. Session history, events, questions, metrics, schedules, and the FTS5 memory index live in one WAL-mode SQLite database at `$FLEET_HOME/fleet.db`. Agent definitions live in `agents/*.md`, notes live in `memory/*.md`, and local credentials live in `secrets.toml`, `web.token` (the fallback bearer token for `/auth` and API calls), and `web.cookie`.

```mermaid
flowchart LR
  Operator["Operator CLI"] -->|"admin.sock (0600, UID and PGID check)"| Daemon["fleet daemon"]
  Browser["Browser (127.0.0.1:7420)"] -->|"nonce to HttpOnly cookie and Origin check"| Daemon
  Telegram["Telegram long-poll"] <-->|"locked to user ID"| Daemon
  Daemon -->|"spawns and supervises"| Agent["Agent session (claude, codex, agy, or script)"]
  Agent -->|"agent.sock (0600, Bearer FLEET_RUN_TOKEN)"| Daemon
  Daemon --> Store["SQLite (fleet.db) and Markdown files"]
```

`fleet` separates operator and agent authority across three local transports. Each path or port can be overridden via environment variables, which worktree lanes use for isolation:

| Transport | Env var and default | Auth and isolation |
| --- | --- | --- |
| Operator IPC | `FLEET_ADMIN_SOCKET`, default `$FLEET_HOME/admin.sock`, mode `0600` | Verifies kernel peer UID and PGID via `LOCAL_PEERPID` and rejects active agent process groups. |
| Agent IPC | `FLEET_AGENT_SOCKET`, default `$FLEET_HOME/agent.sock`, mode `0600` | Mounts only agent-scoped routes and requires `Authorization: Bearer <FLEET_RUN_TOKEN>`. Sessions never receive `FLEET_ADMIN_SOCKET`. |
| Web dashboard | `FLEET_PORT` on `127.0.0.1`, default `7420` | `fleet open` requests a single-use nonce over `admin.sock` and exchanges it at `/auth` for an `HttpOnly; SameSite=Strict` cookie backed by `$FLEET_HOME/web.cookie`, with `Host` and `Origin` checks. |

Agent processes run as your local macOS user under the permission tier configured on the agent (`read-only`, `workspace-write`, or `full-access`), passed through to the underlying harness adapter. `fleet` composes with three optional local tools when installed:

- `hallpass` brokers GitHub credentials, repository allowlists, and policy enforcement.
- `bin/worktree` inside a target repository isolates per-session git worktree lanes, ports, and databases, injecting verified `worktree.env` variables into `claude`, `codex`, and `agy`. Without `bin/worktree`, the default `workspace: auto` policy falls back to `readonly` for report and PR agents or `main` for main-branch agents.
- `rex` hosts interactive terminal takeovers via `fleet attach --rex`.

## Development and verification

Make all code edits inside a linked worktree lane created with `bin/worktree next <branch>` rather than in the primary checkout. See `AGENTS.md` and `.claude/skills/worktree/SKILL.md` for lane commands.

Local checks expect `biome`, `shellcheck`, `cargo-machete`, `cargo-deny`, `cargo-nextest`, `cargo-llvm-cov`, and `cargo-crap`, plus Node and Playwright for `make e2e`.

```sh
make check   # rustfmt, clippy (-D warnings), biome, shellcheck, cargo-machete, cargo-deny, nextest, doctests
make crap    # cargo-llvm-cov + cargo-crap complexity and coverage gate (threshold 30.0)
make e2e     # Playwright dashboard journeys against real fleet daemons
bin/verify   # Full landing gate on a clean committed tree; stamps HEAD^{tree}
```

### Dashboard journey tests

`make e2e` drives the real dashboard in Chromium against real `fleet daemon` processes in temporary `FLEET_HOME` and `HOME` directories using `script`-harness agents. Specs live in `tests/e2e/journeys/` and the daemon harness lives in `tests/e2e/support/fleet.js`.

```sh
cd tests/e2e && npx playwright test decisions
cd tests/e2e && npx playwright test -g "parked question"
```

To test against a specific binary, set `FLEET_BIN=/path/to/fleet`. Failed runs save a Playwright trace, screenshot, and daemon log under `tests/e2e/test-results/`.
