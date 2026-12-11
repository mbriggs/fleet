# Product

<!-- impeccable:product-schema 1 -->

## Platform

web

## Stack

Unbundled static HTML/CSS/ES modules (`assets/dashboard/`) embedded directly into the Rust `fleet` binary via `fleet-assets` (`include_dir!`) and served by `axum` on `127.0.0.1:7420` (zero Node or frontend build step).

## Users

A single developer (Matt) running unattended coding and monitoring agents on an always-on desktop Mac across personal apps, libraries, dotfiles, and infrastructure.

## Product Purpose

`fleet` runs harness-agnostic agents across `claude`, `codex`, `agy`, and shell scripts through a local user daemon. Each workspace agent owns its conversation, memory and named routines. A repo workspace accepts Send, Ask and Design handoffs. The home template supports personal work across projects. The ops coordinator can dispatch work, manage routines across agents and communicate over Telegram.

Each agent is one continuous conversation. Sessions, resets, compactions and memory writes are points on that conversation, not separate things to browse. An agent can work several sessions at once: a message never interrupts a running session, and every new session starts with a fleet-built briefing (the agent's notes, shared memory, the sessions running alongside, and the last 20 messages) so it remembers across resets.

The web dashboard is the primary desktop console for:

1. **Triage:** the agent roster says which agents need a decision, which failed, which are working and what each said last. Parked `fleet ask` questions are answered in one click. Learning is reflective, not manual: retrospectives come from analyzing transcripts, so the dashboard asks for no per-run ratings.
2. **Talking to agents:** open an agent, read its conversation (tool calls with parameters, optionally hidden), and message it; repo agents take Send, Ask or Design handoffs.
3. **Drill-in control:** each agent's Details (routines and schedules, guardrails and calibration, usage, session history and raw logs, definition editing, pause) and Memory (its own notes and charts) slide out on demand inside the agent page.
4. **Shared memory:** the Memory page in the top bar holds what belongs to no single agent (what fleet knows about you and the daily logs), alongside every agent's notes and a search across all of it.

Success means opening `fleet open` and knowing at once what needs judgment, then acting (answer, message, stop, pause, edit memory or definition, create an agent) without dropping back to the terminal.

## Positioning

Unlike harness-specific schedulers or cloud CI dashboards, `fleet` is a local, harness-agnostic orchestrator backed by one unified SQLite store that powers both the dashboard and agents' cross-run memory—and composes cleanly with `hallpass` (GitHub auth/policy), `bin/worktree` (isolated repo lanes), and `rex` (interactive terminal takeover).

## Operating Context

- Runs on an always-on desktop Mac (`launchd` LaunchAgent `com.fleet.daemon`), typically checked in a desktop browser at `http://127.0.0.1:7420`, paired with Telegram for away-from-desk notifications/questions and the `fleet` CLI for terminal workflows.
- First real automations: issue triage + decision-free PR implementation, performance monitoring and optimization, infrastructure monitoring and recommendations, weekly retrospectives, and the ops coordinator on Telegram.
- All state lives in one local WAL-mode SQLite DB (`sessions`, `session_events`, `questions`, `notifications`, `metrics`, `artifacts`, `one_shots`, `agent_runtime`, `telegram_state`, `memory_fts`) with live WebSocket updates on `/api/live`.

## Capabilities and Constraints

- **API:** the dashboard reads `/api/agents`, `/api/agents/{name}`, `/api/agents/{name}/conversation`, `/api/memory` + `/api/memory/charts` + `/api/memory/file` + `/api/memory/search`, and posts `/api/agents/{name}/messages`, `/api/agents/{name}/run|pause|unpause|calibrate`, `/api/sessions/{id}/cancel|resume|rate`, `/api/questions/{id}/answer`, and `/api/schedules`, with live updates over WebSocket `/api/live` (legacy SSE `/api/events` returns `410 Gone`).
- **Zero frontend build tooling:** static HTML/CSS/ES modules ship inside `assets/dashboard/` (embedded via `fleet-assets`), compiled into the single Rust binary with `cargo build`.
- **Single-user localhost tool:** no multi-tenant login walls, marketing copy, or fabricated commercial claims; authenticated locally via `fleet open` (`/auth` cookie exchange with Host/Origin checks).
- **Real data only:** empty states must teach the real CLI/UI workflow when no sessions/metrics/agents exist yet; no fake production metrics baked into the shipping UI.

## Evidence on Hand

- 10-crate Cargo workspace (`fleet-core`, `fleet-assets`, `fleet-api`, `fleet-harness`, `fleet-store`, `fleet-telegram`, `fleet-runtime`, `fleet-web`, `fleet-cli`, and root `fleet` binary).
- Embedded dashboard in `assets/dashboard/`, installed CLI (`fleet`), skills (`assets/skills/fleet`, `assets/skills/fleet-run`), Rust unit + real-daemon integration tests, and 67 Playwright dashboard E2E journeys.

## Product Principles

- **Triage first, never bury pending human decisions:** parked `fleet ask` questions and tripped circuit breakers demand immediate clarity and one-click action.
- **Live truth over polling lag:** WebSocket `/api/live` updates should reflect active sessions, streaming output, metrics, and answered questions smoothly without jarring scroll resets or lost form input.
- **Memory lives where it belongs:** an agent's notes and charts are edited from that agent's page; memory every agent reads (about you, daily logs) lives on its own Memory page, because it belongs to no single agent. Every new session reads both.
- **No duplicated controls:** one control per job on screen; the agent head's buttons are the side panel's tabs, and the roster's New agent replaces the top bar's.
- **Configuration is a drill-in:** the agent page leads with the conversation; harness, schedule, guardrails and history are one click away, not in the header.
- **Quiet confidence on healthy runs:** healthy no-op automation stays calm and scannable; failures, regressions, and human gates stand out unmistakably.
