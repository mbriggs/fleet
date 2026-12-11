---
name: fleet
description: "Manage harness-agnostic local agents and workspace routines with fleet: create or edit agent and routine files, run calibration baselines, set guardrails/schedules, inspect sessions/metrics/memory, or run a retrospective."
disable-model-invocation: true
---

# Fleet

`fleet` runs harness-agnostic agents across `claude`, `codex`, `agy`, and `script` through a local user daemon. Every workspace gets one logical agent (`ops` for top-level fleet coordination, one workspace agent per repository, plus an optional `home` workspace for notes and research). Agents live at `$FLEET_AGENTS_DIR/<name>/agent.md` with named routines at `$FLEET_AGENTS_DIR/<name>/routines/<routine>.md`.

## Author a workspace agent and its routines

1. Create a workspace agent, `home` base, or top-level `ops` coordinator:
   - `fleet agent init <name> --harness claude --repo ~/src/<name>`
   - `fleet agent init home --template home --harness claude --repo ~/home`
   - `fleet agent init ops --template ops --harness claude`
2. Add named routines under an agent (they share `memory/agents/<name>.md` and run concurrently with interactive messages):
   - `fleet routine init <agent>:<routine> --template <default|issue-triage|perf-monitor|infra-monitor|retro> [--schedule "<cron>"]`
3. Inspect or refine definitions (`fleet agent show <name>`, `fleet routine show <agent>:<routine>`, or edit in the dashboard Details panel):
   - Operational settings (`harness`, `repo`, `workspace`, `secrets`, `env`, `post_check`, `guardrails`, `extra_args`) live on the parent agent.
   - Routines declare `schedule` (omit for manual-only), `pre_check`, and optional `delivery`, `permissions` (clamped to the parent), `model`, `effort`, `overlap`, `missed_schedule`, and `notify`.
   - Add a `pre_check` command whenever a cheap shell check can exit non-zero to skip no-op runs without invoking an LLM.
   - Declare non-GitHub credentials by key name under `secrets: [...]` on the parent agent (stored in `$FLEET_HOME/secrets.toml`, never in agent or routine Markdown).
4. Run a calibration baseline and apply guardrails to the parent agent:
   - `fleet run <agent>:<routine> --calibrate --wait`
   - `fleet agent calibrate <agent> --apply`

## Inspect, dispatch, resume, or attach to sessions

- `fleet open` opens the authenticated web dashboard (sets the `HttpOnly` session cookie).
- `fleet agent list|init|show|calibrate|delete`
- `fleet routine list [agent | --all]` / `fleet routine init|show|edit|delete <agent>:<routine>`
- `fleet run <agent[:routine]> [--wait]`
- `fleet pause <agent[:routine]>` / `fleet unpause <agent[:routine]>` (pausing an agent pauses all of its routines)
- `fleet send <agent> "<text>" [--mode send|ask|design] [--wait]` (alias for `fleet message`)
- `fleet schedule add <agent[:routine]> --at <+30m|RFC3339> [--prompt "<text>"]`
- `fleet sessions [--agent <name>] [--json]`
- `fleet logs <session-id> [--raw]`
- `fleet resume <session-id> "<prompt>" [--wait]`
- `fleet attach <session-id> [--rex]`
- `fleet memory list|show|append|search`
- `fleet metric list [--agent <name>]`
- `fleet secret sync` mirrors `op://` 1Password references from `secrets.toml` into macOS Login Keychain.
