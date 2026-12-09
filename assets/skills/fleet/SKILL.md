---
name: fleet
description: "Manage harness-agnostic local agents with fleet: create or edit agent files, run calibration baselines, set guardrails/schedules, inspect sessions/metrics/memory, or run a retrospective."
disable-model-invocation: true
---

# Fleet

`fleet` runs harness-agnostic agents across `claude`, `codex`, `agy`, and `script` through a local user daemon. Every agent—routine, repo, or concierge—lives as a Markdown file with YAML frontmatter in `$FLEET_AGENTS_DIR` (default `~/.local/share/fleet/agents`).

## Author and calibrate a new agent

1. Create a draft agent: `fleet agent init <name> --template <default|issue-triage|perf-monitor|infra-monitor|retro|concierge|repo> --harness <claude|codex|agy|script> [--repo <path>]`.
2. Inspect or refine `<name>.md` (`fleet agent show <name>` or edit in the dashboard Details panel):
   - Leave `workspace: auto` for repos with `bin/worktree` (lanes), `workspace: main` + `delivery: main` for push-to-main repos, or `workspace: readonly` + `delivery: report` for monitoring agents.
   - Add a deterministic `pre_check` command whenever a cheap shell check can exit non-zero to skip no-op sessions without invoking an LLM.
   - Declare non-GitHub credentials by key name under `secrets: [...]` (stored in `$FLEET_HOME/secrets.toml`, never in `<name>.md`).
3. Run a calibration baseline: `fleet run <name> --calibrate --wait`.
4. Apply calibrated guardrails: `fleet agent calibrate <name> --apply`.

## Inspect, message, resume, or attach to sessions

- `fleet open` — open the authenticated web dashboard (sets the `HttpOnly` session cookie).
- `fleet agent list` / `fleet agent pause|unpause <name>`
- `fleet message <agent> "<text>" [--mode send|ask|design] [--wait]`
- `fleet sessions [--agent <name>] [--json]`
- `fleet logs <session-id> [--raw]`
- `fleet resume <session-id> "<prompt>" [--wait]`
- `fleet attach <session-id> [--rex]`
- `fleet memory list|show|append|search`
- `fleet metric list [--agent <name>]`
- `fleet secret sync` — mirror `op://` 1Password references from `secrets.toml` into macOS Login Keychain.
