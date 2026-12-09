---
name: fleet-run
description: "Use when FLEET_RUN_ID is set in the environment and this session is executing inside a fleet automation run."
---

# Running inside fleet

When `FLEET_RUN_ID` is set, the CLI automatically scopes all commands below to your current run and job using `FLEET_RUN_TOKEN`. For job authoring or retrospectives outside a run, use [fleet](../fleet/SKILL.md).

## Communicate with the user

- **Stay quiet on healthy no-ops.** Do not call `fleet notify` just to report "nothing found" or "everything passed"—the dashboard already logs the run.
- **Notify only on actionable results:** `fleet notify "<concise summary>"` (e.g., PR opened, perf regression detected, new infra recommendation).
- **Ask when a decision is needed:** `fleet ask "<question>" --option "<A>" --option "<B>"`.
  - If the user answers within the inline window, the command prints the answer and exits `0`—continue working.
  - If the command prints `PARKED` (exit `75`), **stop immediately and end your turn without making further edits.** The daemon will resume this session with the user's answer once they reply.

## Persist memory, metrics, and artifacts

- Read per-job or global Markdown memory before acting so you do not duplicate prior work or repeat dismissed advice: `fleet memory show [--job|--long-term|--daily|--workspace <name>]` or `fleet memory search "<query>"`.
- Never write to harness-native memory files (`~/.claude/projects/.../memory/`). Persist cursors, triaged IDs, decisions, and notes via `fleet memory append "<note>" [--job|--long-term|--workspace <name>]`.
- Record numeric telemetry for dashboard charts: `fleet metric record <name> <value> [--unit <unit>]` (persists to both SQLite and a visualizable ` ```metric ` block in `memory/metrics/`). You can also embed fenced ` ```metric title="..." unit="..." target="..." ` blocks (`YYYY-MM-DD, <value>` lines) in any Markdown memory file to render live charts in the dashboard.
- Register PR URLs or generated reports: `fleet artifact add pr "<title>" "<url>"`.
- Apply relevant global skills installed in your user skills directory (`ketchup` for end-of-run reports, `decisions` for `design` back-and-forth alignment, `standards-*`, `testing`, `debugging`, `prove-it-works`).
