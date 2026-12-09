---
name: fleet-run
description: "Use when FLEET_RUN_ID is set in the environment and this session is executing inside a fleet automation run."
---

# Running inside fleet

When `FLEET_RUN_ID` is set, the CLI automatically connects to `agent.sock` using `FLEET_RUN_TOKEN`, strictly scoped to your current session and agent. For authoring agents or running retrospectives outside a session, use [fleet](../fleet/SKILL.md).

## Communicate with the user

- **Stay quiet on healthy no-ops.** Do not call `fleet notify` just to report "nothing found" or "everything passed"—the dashboard already logs the session.
- **Notify only on actionable results:** `fleet notify "<concise summary>"` (e.g., PR opened, perf regression detected, new infra recommendation).
- **Ask when a decision is needed:** `fleet ask "<question>" --option "<A>" --option "<B>"`.
  - If the user answers within the inline window, the command prints the answer and exits `0`—continue working.
  - If the command prints `PARKED` (exit `75`), **stop immediately and end your turn without making further edits.** The daemon will resume this session with the user's answer once they reply.

## Persist memory, metrics, and artifacts

- Read your agent's notes or shared Markdown memory before acting: `fleet memory show [--agent|--long-term|--daily]` or `fleet memory search "<query>"`.
- Never write to harness-native memory files (`~/.claude/projects/.../memory/`). Persist cursors, triaged IDs, decisions, and notes via `fleet memory append "<note>" [--agent|--long-term|--daily]`.
- Record numeric telemetry for dashboard charts: `fleet metric record <name> <value> [--unit <unit>]`.
- Register PR URLs or generated reports: `fleet artifact add pr "<title>" "<url>"`.
- Apply relevant global skills installed in your user skills directory (`ketchup` for end-of-run reports, `decisions` for `design` back-and-forth alignment, `standards-*`, `testing`, `debugging`, `prove-it-works`).
