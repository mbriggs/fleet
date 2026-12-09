---
name: fleet
description: "Manage harness-agnostic scheduled automations with fleet: create or edit job files, run calibration baselines, set guardrails/schedules, inspect runs/metrics/state, or run a retrospective."
disable-model-invocation: true
---

# Fleet

`fleet` runs scheduled and one-shot automations across `claude`, `codex`, `agy`, and `script` harnesses through a local user daemon. Jobs live as Markdown files with YAML frontmatter in `$FLEET_JOBS_DIR` (default `~/.local/share/fleet/jobs`).

## Author and calibrate a new job

Do not turn `enabled: true` on a recurring job before running a baseline.

1. Create a draft job: `fleet job init <name> --template <default|issue-triage|perf-monitor|infra-monitor|retro|concierge> --harness <claude|codex|agy|script> [--repo <path>]`.
2. Edit the generated `<name>.md` frontmatter and prompt:
   - Leave `workspace: auto` for repos with `bin/worktree` (lanes) or set `workspace: main` + `delivery: main` for push-to-main repos like `dots`. Use `workspace: readonly` + `delivery: report` for monitoring jobs.
   - Add a deterministic `pre_check` command whenever a cheap shell check can exit non-zero to skip no-op runs without invoking an LLM.
   - Declare non-GitHub credentials by key name under `secrets: [...]` (stored in `$FLEET_HOME/secrets.toml`, never inside the job `.md` file).
3. Run a supervised calibration baseline: `fleet run <name> --calibrate --wait`.
4. Inspect observed duration, turns, cost, and output (`fleet runs --job <name>` and `fleet logs <run-id>`).
5. Apply generous guardrails from the observed baseline: `fleet job calibrate <name> --apply`.
6. Enable the schedule (`enabled: true` in `<name>.md` or `fleet job enable <name>`).

## Inspect, resume, or rate runs

- `fleet runs [--job <name>] [--json]` — list recent runs with status, tokens, cost, and ratings.
- `fleet logs <run-id>` — read normalized events or `--raw` for the full harness log.
- `fleet resume <run-id> "<prompt>"` — continue a completed, failed, interrupted, or parked run headlessly.
- `fleet attach <run-id> [--rex]` — drop into the run's worktree with the harness's native interactive resume.
- `fleet rate <run-id> <1|-1> [--note "..."]` — record quality feedback for retrospectives.
- `fleet memory list|show|append|search` — read, append to, or search Markdown memory (`MEMORY.md`, daily logs, `jobs/*.md`, `workspaces/*.md`).
- `fleet metric list --job <name>` — view recorded perf/infra metrics.
- `fleet secret sync` — mirror `op://` 1Password references from `secrets.toml` into macOS Login Keychain for LaunchAgent use.

## Register workspaces and dispatch handoffs

- `fleet workspace add <name> <path> [--description "..."] [--harness claude|codex|agy] [--mode auto|lane|main|readonly] [--delivery pr|main|report] [--post-check "<cmd>"]`
- `fleet workspace list` / `fleet workspace remove <name>`
- `fleet handoff <workspace> "<brief>" --mode <send|ask|design> [--file path.md] [--harness ...] [--wait]`
  - `send`: run autonomously to completion in the workspace and finish with a plain-English `ketchup` status report.
  - `ask`: read-only research & Q&A with session preserved for follow-ups.
  - `design`: back-and-forth alignment via `fleet ask` (following `decisions` skill, one decision per message), then execute and finish with a `ketchup` status report.

## Run a retrospective

A retrospective improves concrete files (job `.md` prompts/guardrails, pre-checks, or repo skills) and proposes changes as a diff/PR for review rather than silently rewriting prompts.

1. Pull recent history: `fleet runs [--job <name>] --limit 30 --json` and `fleet messages --limit 50 --json`.
2. Look for failures, `timed_out` runs, repeated `fleet ask` interruptions, negative ratings/notes, and cost/duration outliers.
3. For each concrete issue, change the smallest artifact that fixes the root cause (a `pre_check`, clearer job instructions, updated guardrails, or a helper script) and leave the diff for the user to review.
