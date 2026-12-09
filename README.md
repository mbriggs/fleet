# fleet

Harness-agnostic scheduler, runner, dashboard, and messaging daemon for `claude`, `codex`, `agy`, and shell-script automations.

`fleet` runs as a single user-level Rust binary (`launchd` LaunchAgent on macOS) and composes with:

- **hallpass** for GitHub credentials, repo allowlists, signing, and policy enforcement.
- **bin/worktree** (`create-worktree-lanes`) for isolated repo lanes, port/DB isolation, landing, and merged-PR cleanup—injecting verified `worktree.env` variables into `codex` and `agy` as well as `claude`.
- **rex** for interactive terminal takeover (`fleet attach <run-id> --rex`).

## Quick start

```sh
make install           # builds release binary, installs ~/.local/bin/fleet, skills, and LaunchAgent
fleet status           # verify daemon and dashboard URL (default http://127.0.0.1:7420)
fleet doctor           # check skills, daemon PATH, harnesses, hallpass, and Telegram
```

Remove everything with `fleet uninstall` (or `fleet uninstall --purge` to also delete `$FLEET_HOME`).

## Creating and calibrating a job

Jobs live as Markdown files with YAML frontmatter in `$FLEET_JOBS_DIR` (default `~/.local/share/fleet/jobs`, or set `jobs_dir` in `$FLEET_HOME/config.toml` to point at a git repo):

```sh
fleet job init issue-triage --template issue-triage --harness claude --repo ~/src/my-app
fleet run issue-triage --calibrate --wait
fleet job calibrate issue-triage --apply
fleet job enable issue-triage
```

Built-in templates: `default`, `issue-triage`, `perf-monitor`, `infra-monitor`, `retro`, `concierge`.

### One-shot schedules

```sh
fleet schedule add issue-triage --at +30m
fleet schedule add perf-monitor --at 2026-12-09T03:00:00Z
fleet schedule list
```

### Resuming and taking over runs

```sh
fleet resume <run-id> "also add a regression test"
fleet attach <run-id>         # interactive native resume in the run's worktree
fleet attach <run-id> --rex   # open in a new Rex window
```

## Agent CLI (scoped per run)

Inside a run, `fleet` sets `FLEET_RUN_ID`, `FLEET_JOB_NAME`, `FLEET_SOCKET`, and a scoped `FLEET_RUN_TOKEN`. Running agents can only call run-scoped verbs for their own job:

- `fleet ask "<question>" --option A --option B` — sends the question to Dashboard/Telegram; waits briefly for an inline reply, otherwise parks the run in `waiting_for_human` (exits `75`) and resumes automatically once answered.
- `fleet notify "<message>"` — fire-and-forget update (runs default to silent on healthy completion).
- `fleet state get|set|list|delete <key> [value]` — cross-run memory shared with and editable in the dashboard.
- `fleet metric record <name> <value> [--unit <unit>]` — time-series metrics for perf/infra charts.
- `fleet artifact add <kind> <label> <url-or-path>` — attach PRs or reports to the run.

## Telegram backend and concierge agent

Configure a bot token (stored in `$FLEET_HOME/secrets.toml` mode `0600`) locked to your numeric Telegram user ID:

```sh
fleet telegram setup --token "<BOT_TOKEN>" --user-id <YOUR_NUMERIC_ID>
fleet install   # restarts the LaunchAgent with Telegram enabled
```

Telegram uses outbound long-polling (no inbound ports required). It supports:
- Inline keyboard buttons and reply-to-message answers for `fleet ask` (resumes the parked run automatically).
- Deterministic zero-LLM slash commands: `/status`, `/jobs`, `/runs`, `/run <job>`, `/pause <job>`, `/resume <job>`, `/new`.
- Free-form messages routed to your `concierge` job with rolling session reuse.

## Environment overrides (lane-friendly)

- `FLEET_HOME` (default `~/.local/share/fleet`)
- `FLEET_JOBS_DIR` (default `$FLEET_HOME/jobs`)
- `FLEET_SOCKET` (default `$FLEET_HOME/fleet.sock`)
- `FLEET_PORT` (default `7420`)

## Dashboard journey tests

`make e2e` drives the real dashboard in Chromium against a real `fleet daemon`. Each test boots its own daemon in a temp `FLEET_HOME` on a free port, with `HOME` isolated too, and seeds `script`-harness jobs (plain `/bin/sh`). Every run is real (runner, SQLite, SSE, `fleet ask` parking and resume) but finishes in milliseconds, so the suite runs in parallel in a few seconds with no retries.

- Specs live in `tests/e2e/journeys/`; the daemon harness and seeded jobs are in `tests/e2e/support/fleet.js`.
- Run one file or test: `cd tests/e2e && npx playwright test decisions` or `npx playwright test -g "parked question"`.
- Point at another binary with `FLEET_BIN=/path/to/fleet`.
- Failures keep a Playwright trace, a screenshot, and the daemon log under `tests/e2e/test-results/`.
