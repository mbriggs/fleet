---
name: fleet
description: "Manage Fleet agents and routines, set schedules and guardrails, inspect sessions, metrics and memory, or run a retrospective."
disable-model-invocation: true
---

# Fleet

`fleet` runs harness-agnostic agents across `claude`, `codex`, `agy`, and `script` through a local user daemon. Every workspace gets one logical agent (`ops` for top-level fleet coordination, one workspace agent per repository, plus an optional `home` workspace for notes and research). Agents live at `$FLEET_AGENTS_DIR/<name>/agent.md` with named routines at `$FLEET_AGENTS_DIR/<name>/routines/<routine>.md`.

## Author a workspace agent and its routines

Before creating a routine or changing its judgment calls, read the project instructions. For an existing agent, check its routines and `fleet memory show --agent <agent>`. Interview the user only about missing decisions that would change a run. Offer a concrete borderline case and a recommended default. Ask separately what merits tracking, what warrants an interruption and what Fleet may do on its own. Where relevant, weigh cost and upkeep against the risk of leaving things alone.

Once the agent exists, save project-wide trade-offs and accepted risks with their revisit conditions in `fleet memory append "NOTE" --agent <agent>`. Put routine-specific decisions in the routine, including when to consult those notes. Schedule-only edits keep the existing decisions.

Model routines receive the parent instructions followed by the task. Keep the shared role and workspace boundaries on the parent. Specify the evidence, stable work keys and stopping conditions in each task. A routine prompt override replaces the task for that run. Script routines execute the saved script with the override as data in `FLEET_PROMPT`.

1. Create a workspace agent, `home` base, or top-level `ops` coordinator:
   - `fleet agent init <name> --harness claude --repo ~/src/<name>`
   - `fleet agent init home --template home --harness claude --repo ~/home`
   - `fleet agent init ops --template ops --harness claude`
2. Add named routines under an agent (they share `memory/agents/<name>.md` and run concurrently with interactive messages):
   - `fleet routine init <agent>:<routine> --template <default|issue-triage|perf-monitor|infra-monitor|retro|patrol> [--schedule "<cron>"]`
3. Inspect or refine definitions (`fleet agent show <name>`, `fleet routine show <agent>:<routine>`, or edit in the dashboard Details panel):
   - Operational settings (`harness`, `repo`, `workspace`, `secrets`, `env`, `post_check`, `guardrails`, `extra_args`) live on the parent agent.
   - For manual-only runs use the `default` template without a schedule. Other templates supply a schedule. Check the saved `schedule`, `pre_check`, and optional `delivery`, `permissions` (clamped to the parent), `memory` (`read-write`, `append-only`, or `read-only`), `model`, `effort`, `overlap`, `missed_schedule`, and `notify`.
   - For deterministic no-ops, a trusted `pre_check` can exit zero after printing only `FLEET_CHECK={"state":"no_work","detail":"Empty queue"}` or `FLEET_CHECK={"state":"healthy","coverage":["web"],"detail":"Ready"}`. Return zero without a marker when investigation is needed. Ordinary nonzero exits skip the run.
   - Use `fleet work --json` or `fleet work --agent NAME` to review blocked work and coverage. From an operator terminal, `fleet work verify|dismiss NAME KEY REASON` closes a work item and `fleet work retire NAME KEY REASON` removes a coverage check. Use `fleet work acknowledge NAME SESSION_ID REASON` to acknowledge the current standalone routine alert. Review session outcomes separately from process status and verify claimed deliveries against the linked PRs.
   - Declare non-GitHub credentials by key name under `secrets: [...]` on the parent agent (stored in `$FLEET_HOME/secrets.toml`, never in agent or routine Markdown).
4. Run a calibration baseline and apply guardrails to the parent agent:
   - `fleet run <agent>:<routine> --calibrate --wait`
   - `fleet agent calibrate <agent> --apply`

## Inspect, dispatch, resume, or attach to sessions

- `fleet open` opens the authenticated web dashboard (sets the `HttpOnly` session cookie). `fleet open --remote` prints a single-use login link for the first `allowed_hosts` name.
- `fleet agent list|init|show|calibrate|delete`
- `fleet routine list [agent | --all]` / `fleet routine init|show|edit|delete <agent>:<routine>`
- `fleet run <agent[:routine]> [--wait]`
- `fleet pause <agent[:routine]>` / `fleet unpause <agent[:routine]>` (pausing an agent pauses all of its routines)
- `fleet thread list [--agent <name>] [--all]` / `fleet thread show <ref>` / `fleet thread start <agent> "<text>" [--key <slug>] [--mode send|ask|design]` / `fleet thread reply <ref> "<text>"` / `fleet thread verify|dismiss <ref> "<reason>"`
- `fleet routine init ops:review --template thread-review` enables review of changed threads every 15 minutes. Inspect decisions with `fleet ops log [--thread <ref>] [--corrected] [--json]`. Correct Ops or accept a dismissal from Threads.
- Ops writes a summary each morning in its `daily-summary` routine, and its `patrol` keeps that current with `fleet summary update`. Installing Fleet adds both once. Read it with `fleet summary show`. Fleet sends it if you haven't read it within two hours.
- `fleet send <agent> "<text>" [--mode send|ask|design] [--wait]` (starts a thread for workspace agents or continues the rolling inbox thread for conversational agents)
- `fleet schedule add <agent[:routine]> --at <+30m|RFC3339> [--prompt "<text>"]`
- `fleet sessions [--agent <name>] [--json]`
- `fleet logs <session-id> [--raw]`
- `fleet resume <session-id> "<prompt>" [--wait]`
- `fleet attach <session-id> [--rex]`
- `fleet memory list|show|append|write|search`
- `fleet metric list [--agent <name>]`
- `fleet secret sync` mirrors `op://` 1Password references from `secrets.toml` into macOS Login Keychain.
- `fleet tui` answers questions and follows threads in the terminal (operator only, needs a terminal).
