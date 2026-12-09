# Product

<!-- impeccable:product-schema 1 -->

## Platform

web

## Stack

Single-file static HTML/CSS/JS (`assets/dashboard/index.html`) embedded directly into the Rust `fleet` binary via `include_str!` and served by `axum` on `127.0.0.1:7420` (zero Node or frontend build step).

## Users

A single developer (Matt) running unattended coding and monitoring agents on an always-on desktop Mac across personal apps, libraries, dotfiles, and infrastructure.

## Product Purpose

`fleet` runs harness-agnostic agents across `claude`, `codex`, `agy`, and shell scripts through a local user daemon. The operator thinks in **agents**, not runs or jobs: some agents have a schedule, some work when messaged, each registered repo is an agent that takes handoffs, and the concierge is the assistant also reachable on Telegram.

Each agent is one continuous conversation. Sessions, resets, compactions and memory writes are points on that conversation, not separate things to browse. An agent can work several sessions at once: a message never interrupts a running session, and every new session starts with a fleet-built briefing (the agent's notes, shared memory, the sessions running alongside, and the last 20 messages) so it remembers across resets.

The web dashboard is the primary desktop console for:

1. **Triage:** the agent roster says which agents need a decision, which failed, which are working and what each said last. Parked `fleet ask` questions are answered in one click. Learning is reflective, not manual: retrospectives come from analyzing transcripts, so the dashboard asks for no per-run ratings.
2. **Talking to agents:** open an agent, read its conversation (tool calls with parameters, optionally hidden), and message it; repo agents take Send, Ask or Design handoffs.
3. **Drill-in control:** each agent's Details (schedule, guardrails and calibration, usage, session history and raw logs, definition editing, pause) and Memory (its own notes and charts) slide out on demand inside the agent page.
4. **Shared memory:** the Memory page in the top bar holds what belongs to no single agent (what fleet knows about you and the daily logs), alongside every agent's notes and a search across all of it.

Success means opening `fleet open` and knowing at once what needs judgment, then acting (answer, message, stop, pause, edit memory or definition, create an agent) without dropping back to the terminal.

## Positioning

Unlike harness-specific schedulers or cloud CI dashboards, `fleet` is a local, harness-agnostic orchestrator backed by one unified SQLite store that powers both the dashboard and agents' cross-run memory—and composes cleanly with `hallpass` (GitHub auth/policy), `bin/worktree` (isolated repo lanes), and `rex` (interactive terminal takeover).

## Operating Context

- Runs on an always-on desktop Mac (`launchd` LaunchAgent `com.fleet.daemon`), typically checked in a desktop browser at `http://127.0.0.1:7420`, paired with Telegram for away-from-desk notifications/questions and the `fleet` CLI for terminal workflows.
- First real automations: issue triage + decision-free PR implementation, performance monitoring and optimization, infrastructure monitoring and recommendations, weekly retrospectives, and a Telegram concierge agent.
- All state lives in one local WAL-mode SQLite DB (`runs`, `run_events`, `metrics`, `job_state`, `artifacts`, `messages`, `one_shots`, `job_runtime`) with live SSE updates on `/api/events`.

## Capabilities and Constraints

- **API:** the dashboard reads `/api/agents`, `/api/agents/{name}`, `/api/agents/{name}/conversation`, and posts `/api/agents/{name}/messages`. It must also keep working against `/api/overview`, `/api/jobs` (`GET`/`POST`), `/api/jobs/{name}/run|pause|unpause|calibrate`, `/api/runs`, `/api/runs/{id}` + `resume|cancel|rate` (`rate` stays in the API; the dashboard no longer calls it), `/api/messages` + `answer`, `/api/metrics`, `/api/state` (`GET`/`PUT`/`DELETE`), `/api/schedules`, and SSE `/api/events`.
- **Zero frontend build tooling:** everything ships inside `assets/dashboard/index.html` (embedded via `include_str!`), compiled into the single Rust binary with `cargo build`.
- **Single-user localhost tool:** no login walls, marketing copy, or fabricated commercial claims.
- **Real data only:** empty states must teach the real CLI/UI workflow when no runs/metrics/jobs exist yet; no fake production metrics baked into the shipping UI.

## Evidence on Hand

- Live Rust daemon and full REST + SSE API in `src/web.rs`, `src/db.rs`, `src/runner.rs`, and `src/domain.rs`.
- Current placeholder dashboard in `assets/dashboard/index.html` (incumbent anti-reference to replace).
- Installed CLI (`fleet`), skills (`assets/skills/fleet`, `assets/skills/fleet-run`), and 20 passing unit/integration tests.

## Product Principles

- **Triage first, never bury pending human decisions:** parked `fleet ask` questions and tripped circuit breakers demand immediate clarity and one-click action.
- **Live truth over polling lag:** SSE updates should reflect active runs, streaming output, metrics, and answered questions smoothly without jarring scroll resets or lost form input.
- **Memory lives where it belongs:** an agent's notes and charts are edited from that agent's page; memory every agent reads (about you, daily logs) lives on its own Memory page, because it belongs to no single agent. Every new session reads both.
- **No duplicated controls:** one control per job on screen; the agent head's buttons are the side panel's tabs, and the roster's New agent replaces the top bar's.
- **Configuration is a drill-in:** the agent page leads with the conversation; harness, schedule, guardrails and history are one click away, not in the header.
- **Quiet confidence on healthy runs:** healthy no-op automation stays calm and scannable; failures, regressions, and human gates stand out unmistakably.
