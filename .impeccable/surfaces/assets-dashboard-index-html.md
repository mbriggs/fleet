---
version: 1
slug: "assets-dashboard-index-html"
primary_target: "assets/dashboard/index.html"
related_targets: []
---

# Surface Brief: fleet Dashboard

- **Target:** `assets/dashboard/index.html`
- **Mode:** `operate`
- **Audience & Task:** A single developer at a desktop Mac triaging agents, answering parked `fleet ask` questions, talking to agents through one continuous conversation each, and drilling into an agent's details and memory.
- **Constraints:** Single-file static HTML/CSS/JS embedded via `include_str!` into the Rust binary (`127.0.0.1:7420`), zero build step, offline-ready, preserving every `/api/*` and SSE `/api/events` endpoint.

## Direction contract

- **THESIS:** An SBB-inspired Swiss transit departure board for autonomous coding agents—replacing the generic dark-slate devtool card grid with cool daylight paper, strict tabular timetable columns, and signal red reserved solely for parked human decisions and failures.
- **OWN-WORLD:** Cool station paper `#F7F7F5`, recessed stone `#ECECE8` inspection/header bands, pure `#FFFFFF` active ledger surface, deep carbon `#141517` top command bar and ink, signal red `#D62828` strictly for parked questions and failures, Swiss signal emerald `#157A4B` for completed runs, transit blue `#1D4ED8` for live active runs, `1px` structural hairline rules, crisp `2px`–`3px` corner radii, Helvetica Neue / system neo-grotesque UI type paired with tabular SF Mono telemetry.
- **STORY:** Opening `fleet open` proves at once whether any agent needs a human answer, which failed, and which are at work; one click opens an agent's whole conversation, where the operator reads what it did (tool calls with parameters, memory writes, compactions), messages it without interrupting running work, and drills into its details and memory.
- **FIRST VIEWPORT:** Fixed `52px` carbon command bar (`FLEET` with red signal square, `Agents / <agent>` breadcrumb, `Memory`, live indicator, New agent off the roster) over the Agent Roster: station clock and platform announcement, red-topped decision gates for parked questions, then a departure board with one row per agent (line plate, name, latest line, next departure, semaphore state). The agent page is one conversation drawn as a railway line, with sessions, resets, compactions, memory writes and tool calls as stops, a composer at the bottom, and Details and the agent's own Memory in a headerless stone side panel whose tabs are the head's buttons. Shared memory (about you, daily logs, all notes, search) is its own page.
- **FORM:** Swiss Transit Dispatch (position 1 of 7 grounded candidates, IMPECCABLE’S PICK; `seed:c60b74c4e60e9711`).
- **FINISH:** unreviewed and undocumented is unfinished; this build ends with the finish review, the verdict, DESIGN.md, and every shipping raster carrying its provenance
