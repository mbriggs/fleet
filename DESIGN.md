---
name: Fleet Dispatch Console
description: SBB-inspired Swiss transit departure board in cool daylight paper where every agent is a line and each agent's work is one conversation.
colors:
  signal-red: "#D62828"
  signal-red-hover: "#B81F1F"
  signal-red-bg: "#FDF2F2"
  needs-wash: "#FFFBFB"
  stderr-rule: "#F0CACA"
  stderr-ink: "#8E1C1C"
  transit-blue: "#1D4ED8"
  signal-emerald: "#157A4B"
  signal-amber: "#A16207"
  live-pulse: "#22C55E"
  arrival-wash: "#FFF6D6"
  station-paper: "#F7F7F5"
  recessed-stone: "#ECECE8"
  stone-hover: "#E3E3DD"
  ledger-white: "#FFFFFF"
  row-hover: "#F3F3EE"
  structural-rule: "#D4D4CD"
  interior-rule: "#E5E5DF"
  input-border: "#BDBDB5"
  input-border-hover: "#8A8A82"
  scrollbar-thumb: "#C2C2BA"
  scrollbar-thumb-hover: "#9A9A92"
  carbon-ink: "#141517"
  carbon-hover: "#25272B"
  carbon-ink-hover: "#2A2C30"
  carbon-edge: "#090A0B"
  lamp-dark: "#2E3036"
  crumb-separator: "#4A4E57"
  slate-ink: "#4A4D54"
  graphite-ink: "#5D6068"
  bar-muted: "#A6ABB3"
  well-ink: "#E8E8E3"
  well-muted: "#9A9FA8"
  well-key: "#93C5FD"
  well-string: "#86EFAC"
  well-number: "#FCD34D"
  well-error: "#FCA5A5"
typography:
  headline:
    fontFamily: "\"Helvetica Neue\", -apple-system, BlinkMacSystemFont, \"Segoe UI\", Arial, sans-serif"
    fontSize: "28px"
    fontWeight: 700
    lineHeight: 1.05
    letterSpacing: "-0.03em"
  agent-title:
    fontFamily: "\"Helvetica Neue\", -apple-system, BlinkMacSystemFont, \"Segoe UI\", Arial, sans-serif"
    fontSize: "24px"
    fontWeight: 700
    lineHeight: 1.1
    letterSpacing: "-0.03em"
  headline-compact:
    fontFamily: "\"Helvetica Neue\", -apple-system, BlinkMacSystemFont, \"Segoe UI\", Arial, sans-serif"
    fontSize: "23px"
    fontWeight: 700
    lineHeight: 1.05
    letterSpacing: "-0.03em"
  agent-title-compact:
    fontFamily: "\"Helvetica Neue\", -apple-system, BlinkMacSystemFont, \"Segoe UI\", Arial, sans-serif"
    fontSize: "20px"
    fontWeight: 700
    lineHeight: 1.1
    letterSpacing: "-0.03em"
  title-large:
    fontFamily: "\"Helvetica Neue\", -apple-system, BlinkMacSystemFont, \"Segoe UI\", Arial, sans-serif"
    fontSize: "16px"
    fontWeight: 700
    lineHeight: 1.25
    letterSpacing: "-0.015em"
  title:
    fontFamily: "\"Helvetica Neue\", -apple-system, BlinkMacSystemFont, \"Segoe UI\", Arial, sans-serif"
    fontSize: "15px"
    fontWeight: 700
    lineHeight: 1.3
    letterSpacing: "-0.01em"
  body:
    fontFamily: "\"Helvetica Neue\", -apple-system, BlinkMacSystemFont, \"Segoe UI\", Arial, sans-serif"
    fontSize: "14px"
    fontWeight: 400
    lineHeight: 1.5
    letterSpacing: "0em"
  body-small:
    fontFamily: "\"Helvetica Neue\", -apple-system, BlinkMacSystemFont, \"Segoe UI\", Arial, sans-serif"
    fontSize: "13px"
    fontWeight: 400
    lineHeight: 1.45
    letterSpacing: "0em"
  mono:
    fontFamily: "\"SF Mono\", ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace"
    fontSize: "12px"
    fontWeight: 400
    lineHeight: 1.5
    letterSpacing: "0em"
    fontFeature: "\"tnum\""
  mono-readout:
    fontFamily: "\"SF Mono\", ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace"
    fontSize: "18px"
    fontWeight: 700
    lineHeight: 1.2
    letterSpacing: "0em"
    fontFeature: "\"tnum\""
  label:
    fontFamily: "\"Helvetica Neue\", -apple-system, BlinkMacSystemFont, \"Segoe UI\", Arial, sans-serif"
    fontSize: "11px"
    fontWeight: 700
    lineHeight: 1.2
    letterSpacing: "0.06em"
rounded:
  none: "0px"
  micro: "1px"
  control: "2px"
spacing:
  xs: "4px"
  sm: "8px"
  md: "12px"
  base: "16px"
  lg: "20px"
  xl: "24px"
components:
  button-primary:
    backgroundColor: "{colors.carbon-ink}"
    textColor: "{colors.station-paper}"
    rounded: "{rounded.control}"
    padding: "6px 11px"
    height: "32px"
  button-primary-hover:
    backgroundColor: "{colors.carbon-ink-hover}"
  button-signal:
    backgroundColor: "{colors.signal-red}"
    textColor: "{colors.ledger-white}"
    rounded: "{rounded.control}"
    padding: "6px 11px"
    height: "32px"
  button-signal-hover:
    backgroundColor: "{colors.signal-red-hover}"
  button-secondary:
    backgroundColor: "{colors.ledger-white}"
    textColor: "{colors.carbon-ink}"
    rounded: "{rounded.control}"
    padding: "6px 11px"
    height: "32px"
  button-secondary-hover:
    backgroundColor: "{colors.stone-hover}"
  button-subtle:
    backgroundColor: "{colors.ledger-white}"
    textColor: "{colors.slate-ink}"
    rounded: "{rounded.control}"
    padding: "6px 11px"
    height: "32px"
  button-subtle-pressed:
    backgroundColor: "{colors.carbon-ink}"
    textColor: "{colors.station-paper}"
  button-danger:
    backgroundColor: "{colors.ledger-white}"
    textColor: "{colors.signal-red}"
    rounded: "{rounded.control}"
    padding: "6px 11px"
    height: "32px"
  button-danger-hover:
    backgroundColor: "{colors.signal-red-bg}"
  input-field:
    backgroundColor: "{colors.ledger-white}"
    textColor: "{colors.carbon-ink}"
    rounded: "{rounded.control}"
    padding: "0 10px"
    height: "32px"
  segmented-control:
    backgroundColor: "{colors.ledger-white}"
    textColor: "{colors.slate-ink}"
    rounded: "{rounded.control}"
    padding: "3px"
  segmented-control-active:
    backgroundColor: "{colors.carbon-ink}"
    textColor: "{colors.station-paper}"
    rounded: "{rounded.micro}"
    padding: "3px 9px"
  nav-bar:
    backgroundColor: "{colors.carbon-ink}"
    textColor: "{colors.station-paper}"
    height: "52px"
    padding: "0 24px"
  crumb-current:
    backgroundColor: "{colors.station-paper}"
    textColor: "{colors.carbon-ink}"
    rounded: "{rounded.control}"
    padding: "6px 10px"
  line-plate:
    backgroundColor: "{colors.carbon-ink}"
    textColor: "{colors.station-paper}"
    typography: "{typography.label}"
    rounded: "{rounded.control}"
    padding: "0 6px"
    height: "24px"
    width: "38px"
  line-plate-needs:
    backgroundColor: "{colors.signal-red}"
    textColor: "{colors.ledger-white}"
  line-plate-working:
    backgroundColor: "{colors.transit-blue}"
    textColor: "{colors.ledger-white}"
  roster-row:
    backgroundColor: "{colors.ledger-white}"
    textColor: "{colors.carbon-ink}"
    rounded: "{rounded.none}"
    padding: "11px 16px"
    height: "64px"
  roster-row-hover:
    backgroundColor: "{colors.row-hover}"
  roster-row-needs:
    backgroundColor: "{colors.needs-wash}"
  decision-gate:
    backgroundColor: "{colors.ledger-white}"
    textColor: "{colors.carbon-ink}"
    rounded: "{rounded.none}"
    padding: "14px 16px"
  you-bubble:
    backgroundColor: "{colors.ledger-white}"
    textColor: "{colors.carbon-ink}"
    typography: "{typography.body}"
    rounded: "{rounded.none}"
    padding: "9px 12px"
  composer:
    backgroundColor: "{colors.ledger-white}"
    textColor: "{colors.carbon-ink}"
    typography: "{typography.body}"
    rounded: "{rounded.control}"
    padding: "11px 12px 4px"
  memory-index:
    backgroundColor: "{colors.recessed-stone}"
    textColor: "{colors.carbon-ink}"
    rounded: "{rounded.none}"
    padding: "12px"
    width: "280px"
  memory-index-item-current:
    backgroundColor: "{colors.carbon-ink}"
    textColor: "{colors.station-paper}"
    rounded: "{rounded.control}"
    padding: "6px 8px"
  side-panel:
    backgroundColor: "{colors.recessed-stone}"
    textColor: "{colors.carbon-ink}"
    rounded: "{rounded.none}"
    padding: "16px"
    width: "460px"
  panel:
    backgroundColor: "{colors.ledger-white}"
    textColor: "{colors.carbon-ink}"
    rounded: "{rounded.none}"
    padding: "12px 14px"
  tool-well:
    backgroundColor: "{colors.carbon-ink}"
    textColor: "{colors.well-ink}"
    typography: "{typography.mono}"
    rounded: "{rounded.none}"
    padding: "9px 11px"
  output-block:
    backgroundColor: "{colors.ledger-white}"
    textColor: "{colors.carbon-ink}"
    typography: "{typography.mono}"
    rounded: "{rounded.none}"
    padding: "8px 10px"
  output-block-stderr:
    backgroundColor: "{colors.needs-wash}"
    textColor: "{colors.stderr-ink}"
  semaphore:
    backgroundColor: "{colors.signal-emerald}"
    rounded: "{rounded.none}"
    size: "8px"
---

# Design System: Fleet Dispatch Console

## Overview

**Creative North Star: "The Swiss Transit Dispatch Board"**

Fleet Dispatch Console treats autonomous coding and monitoring agents like trains on a Swiss railway timetable rather than widgets in a dark developer dashboard. The workspace sits on cool daylight station paper anchored by a single dark carbon command bar at the top and dark carbon wells for tool parameters and raw logs. Every agent sits on one departure board, and each agent's work reads as one conversation drawn as a railway line, with resets, compactions and memory writes as stops. Crisp 1px hairline rules and tabular numerals let an operator scan overnight automation in seconds and act without leaving the browser.

Visual calm is the default state. Healthy idle agents recede into quiet emerald marks and neutral ledgers while parked human decisions and failures claim immediate attention through a single disciplined accent of signal red. Rather than relying on ambient shadows, gradient chrome, or decorative cards, hierarchy is built from tonal surface stepping, 2px structural top rules, and exact numeric alignment.

**Key Characteristics:**
- Daylight paper, recessed stone, and pure white ledger surfaces anchored by a sticky carbon command bar.
- Strict tabular timetable rhythm with right-aligned monospace numbers and 8px square semaphore state marks.
- Signal red reserved exclusively for parked human judgments, failures, and destructive states.
- One continuous conversation per agent, drawn as a railway line, with configuration and memory in a side panel opened on demand.
- Zero-build native HTML, CSS, and inline SVG craftsmanship designed to stay responsive under live SSE updates without losing scroll or form state.

## Colors

A cool achromatic daylight palette engineered for high-contrast scanning, paired with disciplined railway-signal accents where every hue carries operational meaning.

### Primary
- **Signal Red** (`#D62828`): Reserved for parked human-decision gates (`2px` top rule, primary option button, alert badge), the needs-you line plate and semaphore, failed/tripped semaphores and failure stops on the conversation track, error toasts and the `ERROR` flag on a failed tool call, danger button outlines, sparkline latest-point markers, input carets, and the `10px` topbar brand square.
- **Signal Red Hover** (`#B81F1F`): Hover fill for solid signal-red action buttons and border color for error toasts.
- **Signal Red Tint** (`#FDF2F2`): Hover wash for outline danger buttons (Stop a session) and quiet-destructive buttons (Remove repo).
- **Needs Wash** (`#FFFBFB`): The faint warm wash behind a needs-you roster row and behind stderr output blocks.
- **Stderr Rule / Stderr Ink** (`#F0CACA` / `#8E1C1C`): Border and text of a grouped stderr block on the track; quieter than Signal Red because raw error output is evidence, not a call to act.

### Secondary
- **Transit Blue** (`#1D4ED8`): Live work and links: the working line plate and pulsing semaphore, the blue rail of a live session on the track, its pulsing live stop, the favicon's working rail, and underlined text links.

### Tertiary
- **Signal Emerald** (`#157A4B`): Healthy rest: the `IDLE` semaphore, and `OK` in the Details session history.
- **Signal Amber** (`#A16207`): The `PAUSED` semaphore; caution without competing with Signal Red.
- **Live Pulse** (`#22C55E`): High-luminance `7px` SSE connection indicator on the dark carbon topbar, switching to Signal Red when offline.
- **Arrival Wash** (`#FFF6D6`): The one warm highlight, fading out over `1.4s` on a newly arrived roster row or a deep-linked session.

### Neutral
- **Station Paper** (`#F7F7F5`): Global workspace canvas, the conversation background, current breadcrumb fill, primary button label on carbon ink, and text-selection foreground.
- **Recessed Stone** (`#ECECE8`): Secondary structural band: the Details/Memory side panel, the roster column header row, the New agent form, command chips, the shared-memory chip, and tool-row hover.
- **Stone Hover** (`#E3E3DD`): Hover fill for outline buttons.
- **Ledger White** (`#FFFFFF`): Active data plane—roster body, side-panel sections, your messages, parked decision gates, metric cards, text inputs, and default buttons.
- **Row Hover** (`#F3F3EE`): Hover highlight on roster rows and session-history rows.
- **Structural Rule** (`#D4D4CD`): Primary `1px` hairline borders for the roster, panels, decision gates, the side-panel divider, your message bubbles, the conversation rail, and subtle buttons.
- **Interior Rule** (`#E5E5DF`): Softer `1px` internal dividers: roster rows, Details key/value rows, session-history rows, and sparkline reference lines.
- **Input Border** (`#BDBDB5`): Resting `1px` stroke for text inputs, selects and the composer (Input Border Hover `#8A8A82` on hover, Carbon Ink on focus). Scrollbar thumbs use `#C2C2BA`, darkening to `#9A9A92`.
- **Carbon Ink** (`#141517`): Primary body and heading ink, sticky command bar surface, resting line plates, primary button and active segment fill, `2px` structural top rules on forms and metric panels, focus-visible rings, sparkline polylines, station stops on the track, and the wells for tool parameters and raw logs.
- **Carbon Hover** (`#25272B`): Hover surface for breadcrumbs on the carbon bar. The breadcrumb separator sits in `#4A4E57`; unlit lamps on the line-signal empty state are `#2E3036`.
- **Carbon Ink Hover** (`#2A2C30`): Hover fill for solid carbon primary buttons.
- **Carbon Edge** (`#090A0B`): `1px` perimeter edge on dark carbon containers (topbar bottom, toast).
- **Slate Ink** (`#4A4D54`): Secondary text: speaker labels, stop details, status-line text, roster column headers, and the hollow `NEW` semaphore.
- **Graphite Ink** (`#5D6068`): Tertiary text: the time gutter, `.cell-sub` secondary lines, Details keys, and placeholders.
- **Bar Muted** (`#A6ABB3`): Inactive breadcrumbs, version label and SSE text on carbon ink.
- **Well Ink** (`#E8E8E3`): Text inside the carbon wells (tool parameters and results, raw logs), with `#9A9FA8` for muted text. Tool-parameter JSON is tinted softly against carbon: `#93C5FD` keys, `#86EFAC` strings, `#FCD34D` numbers and literals, `#FCA5A5` a failed result.

### Named Rules
**The Signal Reservation Rule.** Signal Red (`#D62828`) is reserved strictly for items demanding human intervention or signaling failure—parked human-decision gates, failed or timed-out runs, tripped circuit breakers, failure stops, error toasts, and the single `10px` brand mark. Healthy states stay calm in daylight paper, stone, and emerald.

**The Daylight Canvas Rule.** The operating workspace lives on cool daylight paper (`#F7F7F5`), recessed stone (`#ECECE8`), and ledger white (`#FFFFFF`); deep carbon (`#141517`) is confined to the sticky command bar, line plates, and the wells for tool parameters and raw logs, so machine output reads like an embedded instrument rather than a dark-mode skin.

## Typography

**Body Font:** Helvetica Neue (with `-apple-system, BlinkMacSystemFont, "Segoe UI", Arial, sans-serif` fallback).
**Label/Mono Font:** SF Mono (with system monospace fallback) for telemetry, IDs, logs, commands, and status labels.

**Character:** Swiss neo-grotesque clarity paired with disciplined monospace telemetry. UI prose stays compact and unornamented so dense operational tables and live streams remain effortlessly scannable.

### Hierarchy
- **Headline** (`700`, `28px`, `1.05`, `-0.03em`; `23px` at `<=720px`): The roster title, "Agents".
- **Agent Title** (`700`, `24px`, `1.1`, `-0.03em`; `20px` at `<=720px`): The agent's name in the agent-page head.
- **Title Large** (`700`, `16px`, `1.25`, `-0.015em`): Empty-state headings and Markdown `h1` in agent replies; the topbar wordmark uses it at `800`, `-0.02em`.
- **Title** (`700`, `15px`, `1.3`, `-0.01em`): Agent names on roster rows and the New agent form heading. Panel headings drop to `13px`; stop titles on the track are `13px` `700`;.
- **Body** (`400`, `14px`, `1.5`): Conversation messages (agent Markdown capped at `76ch`, your bubbles at `72ch`), decision-gate questions (`78ch`), and the composer.
- **Body Small** (`400`, `13px`, `1.45`): Roster latest lines (two-line clamp), Details values, memory notes, the agent status line, and empty-state paragraphs (`50`–`54ch`). Stop details sit at `12.5px`.
- **Mono** (`400`–`700`, `12px`, `1.5`, tabular figures): Tool-call rows, output blocks, the next-departure time (`13px` `700`), the time gutter and `.cell-sub` lines (`11px`), wells (`11.5px`), and semaphore labels (`11.5px`, `700`, uppercase, `0.02em`).
- **Mono Readout** (`700`, `18px`): The latest value on a metric panel.
- **Label** (`700`, `11px`, `1.2`, `0.06em`, uppercase): Roster column headers, speaker labels, Details keys, tool-detail labels, memory group titles, and form labels. Nothing functional goes below `11px`.

### Named Rules
**The Tabular Telemetry Rule.** Every numeric readout (timestamps, the time gutter, departure times, durations, token counts, costs, counts, and sparkline bounds) renders in monospace with tabular lining figures (`font-variant-numeric: tabular-nums`) and right-aligned numeric columns in the session history, so live SSE updates never make columns jitter.

## Layout

Everything is an agent. The console has three places: the **Agent Roster** (`#/`), an **Agent Page** (`#/agents/<name>`, with `/details` or `/memory` to open the side panel), and the **Memory** page (`#/memory`, or `#/memory/<file>`) for what belongs to no single agent. Runs, jobs and workspaces are implementation words; the UI never makes the operator think in them.

- **Roster:** centered in a `1240px` max-width page (`24px 24px 48px` padding): board head, the decision gate stack, then the agent departure board.
- **Agent Page:** fills the viewport under the topbar. A slim head (`16px 24px 14px`), a one-line conversation toolbar, the conversation scroller (content capped at `900px`, centered), and the composer pinned at the bottom. The conversation is the page; everything else is drilled into.
- **Agent Page height:** the page is pinned to the viewport (`100dvh` minus the bar, grid row `minmax(0, 1fr)`), so a long conversation scrolls inside its own pane and the head and message box never move.
- **Side Panel:** Details and Memory share one `460px` Recessed Stone rail to the right of the conversation (`minmax(0, 1fr) 460px`). On desktop it has no header of its own: the head's `Details` and `Memory` buttons are its tabs (pressed state shows which is open; pressing the open one, or Esc, closes it), and its content starts flush at the top so no second rule competes with the head's. Below `1100px` it floats over the conversation as a full-height sheet (`min(460px, 100vw)`) with a slim title-and-close bar, and carries the toast shadow, because it sits above content.
- **Memory Page:** the same `1240px` page as the roster: a `28px` headline and one sentence on what every session reads, then a `280px` sticky stone index beside the open document (`minmax(0, 1fr)`); below `720px` the index stacks above it.
- **Spacing Rhythm:** a `4px` base (`4px`, `8px`, `12px`, `16px`, `20px`, `24px`).
- **Breakpoints:** `<=1100px` the side panel becomes a sheet and roster columns tighten; `<=720px` the topbar drops the wordmark, roster rows become three-line cards (plate left; name and state, latest line, next departure), and the conversation gutter narrows to `38px`.

### Named Rules
**The Decision-First Fold Rule.** When any agent is parked waiting for a human answer, its gate renders above the roster, the row sorts to the top with a red plate, and the same gate waits inline in that agent's conversation. Pending judgments are never buried.

**The Drill-In Rule.** The agent head shows only state and the one fact that matters for that kind of agent (next departure, repo path, or "on call"). Harness, schedule, guardrails, usage, session history and the definition live in Details; the agent's own notes and charts live in Memory. One control per job: nothing on the page repeats a control that is already visible.

## Elevation & Depth

This system is strictly flat by default. Depth and grouping are communicated through tonal plane contrast (`#F7F7F5` paper canvas, `#ECECE8` recessed stone rail/headers, `#FFFFFF` active ledgers, `#141517` carbon instruments) and explicit `1px` and `2px` hairline borders rather than drop shadows or blur effects.

### Shadow Vocabulary
- **Toast Elevation** (`box-shadow: 0 8px 24px rgba(20, 21, 23, 0.22)`): Applied to the transient bottom-right status toast, and to the Details/Memory side panel only when it floats over the conversation as a sheet (`<=1100px`).

### Named Rules
**The Ruled Plane Rule.** Surfaces stay completely flat at rest and communicate hierarchy through tonal plane stepping (`#F7F7F5` → `#ECECE8` → `#FFFFFF`), `1px` structural hairlines (`#D4D4CD`), and `2px` top accent rules (`#141517` or `#D62828`). Drop shadows appear solely on floating layers: the toast and the side-panel sheet.

## Shapes

The geometry follows Swiss architectural drafting: razor-sharp `0px` right angles for all structural containers and status marks, softened only by a micro `2px` corner radius on interactive controls so clickable affordances distinguish themselves from layout framing.

- **Sharp Structural Rectangles (`0px` radius):** The roster frame, side-panel sections, decision gates, metric panels, the New agent form, your message bubbles, output blocks and carbon wells, every stop on the conversation track, `8px` semaphore squares, the `10px` brand square, and the toast.
- **Micro-Precision Indicators (`1px` radius):** The `7px` SSE live indicator dot and thin scrollbar thumbs.
- **Crisp Interactive Controls (`2px` radius):** Buttons, breadcrumbs, count badges, segmented controls (active segment `1px`), text inputs, selects, the composer box, line plates, command chips, and Memory index items.
- **Semantic Top Rules (`2px solid`):** Top-edge structural bars mark elevated attention (`#D62828` on parked decision gates) or framing (`#141517` on the New agent form and metric panels).

### Named Rules
**The Sharp Ledger, Crisp Control Rule.** Structural containers (the roster, panels, decision gates, metric panels, message bubbles, wells, track stops, and `8px` semaphore squares) remain square (`0px` radius); only interactive controls, badges, and inputs receive a tight `2px` corner radius.

## Components

Controls feel machined, immediate, and uncluttered—fast `140ms–180ms` transitions using crisp deceleration (`cubic-bezier(0.16, 1, 0.3, 1)`), subtle `0.5px` press feedback, and full reduced-motion compliance.

### Buttons
- **Shape:** Crisp interactive corners (`2px` radius), `32px` minimum height (`26px` for compact table row actions), `6px 11px` padding (`3px 8px` compact), `12px` semibold (`600`) label.
- **Primary:** Solid Carbon Ink (`#141517`) fill and border with Station Paper (`#F7F7F5`) text; darkens to `#2A2C30` on hover.
- **Signal (Primary Decision Option):** Solid Signal Red (`#D62828`) fill and border with white (`#FFFFFF`) text; darkens to `#B81F1F` on hover. Used exclusively for the first quick-answer button on a parked human decision.
- **Secondary (Default Outline):** Ledger White (`#FFFFFF`) fill with `1px` Carbon Ink border and ink text; fills with Recessed Stone (`#ECECE8`) on hover.
- **Subtle:** Ledger White (`#FFFFFF`) fill with `1px` Structural Rule (`#D4D4CD`) border and Slate Ink (`#4A4D54`) text; border and text shift to Carbon Ink on hover.
- **Danger:** Ledger White (`#FFFFFF`) fill with `1px` Signal Red border and text; washes with Signal Red Tint (`#FDF2F2`) on hover. Reserved for in-context destructive confirmations (cancel a live run, discard edits).
- **Quiet Destructive (`.btn-subtle.is-destructive`):** Repeated per-row removals (workspaces) rest as Subtle buttons and turn Signal Red only on hover, so a table of rows never shows a column of red at rest.
- **Hover / Focus:** `150ms` easing transitions, `translateY(0.5px)` active press, `0.45` opacity when disabled, and `2px` solid Carbon Ink `focus-visible` outline (`2px` offset).

### Chips
- **Segmented Control:** White track with a `1px` Structural Rule border and `3px` inset; segments are `11.5px` `600` Slate Ink, inverting to Carbon Ink fill with Station Paper text when pressed. Used for New agent kind, the panel switch, and Send / Ask / Design.
- **Command Chips:** Recessed Stone fill with a `1px` Structural Rule border, mono `12px`, `2px` radius. 
- **Ask Chips:** The options a past question offered, shown on the track as small white mono chips; the one chosen gets a Carbon Ink border and bold text.

### Cards / Containers
- **Corner Style:** Sharp `0px` corners across all structural containers.
- **Toast:** Sits `20px` from the bottom-right corner; spans the width at `<=720px`.
- **Background:** Ledger White (`#FFFFFF`) for the roster and for panels on both the paper page and the stone side panel; Recessed Stone (`#ECECE8`) for the side panel itself and the New agent form.
- **Shadow Strategy:** Completely flat (`none`); separation relies on `1px` Structural Rule borders (`#D4D4CD`).
- **Semantic Top Rule:** Parked decision gates carry `border-top: 2px solid #D62828`; the New agent form and metric panels carry `border-top: 2px solid #141517`.
- **Internal Padding:** `10px 14px` panel headers, `12px 14px` panel bodies and metric panels, `14px 16px` decision gates, `16px` the New agent form and the side-panel body.

### Inputs / Fields
- **Style:** Ledger White (`#FFFFFF`) background, `1px solid #BDBDB5` stroke, `2px` radius, `32px` minimum height, `6px 10px` padding, `13px` text, Graphite Ink (`#5D6068`) placeholders, and a Signal Red (`#D62828`) text caret.
- **Hover / Focus:** Border shifts to `#8A8A82` on hover and Carbon Ink (`#141517`) on focus.
- **Error:** Inline monospace Signal Red (`#D62828`) validation message spanning the bottom row of form bars (`role="alert"`).

### Navigation
- **Style:** Sticky `52px` Carbon Ink (`#141517`) top command bar with a `1px` `#090A0B` bottom border, `10px` Signal Red brand square, `FLEET` wordmark plus muted mono version, a breadcrumb (`Agents` / `<agent>`), then `Memory` after a `14px` gap, the live indicator, and a light `New agent` button that hides on the roster, which carries its own.
- **States:** Inactive crumbs sit in Bar Muted (`#A6ABB3`), brighten onto `#25272B` on hover, and invert to Station Paper fill with Carbon Ink text when current. The `Agents` crumb counts agents; while decisions are parked it counts those instead, as a solid Signal Red badge with white numerals.
- **Mobile Treatment (`<=720px`):** Brand collapses to the red square; the top New agent button hides (the roster carries its own).

### Agent Roster & Semaphore Status Mark
- **Column Flow:** a departure board of agents, left to right: `Line` (plate) → `Agent` (name; secondary line is the description, or the repo path) → `Latest` (the last thing said, two lines max, `You:` prefix when it was the operator, relative time beneath; a parked agent shows its question; a silent agent falls back to its latest output) → `Next` (bold mono departure time with the schedule beneath, or a single quiet sans `On request` / `On call`, hidden on mobile cards) → `State`. Repo paths show `~`-abbreviated and keep their last two segments (`…/src/web-app`), full path in the tooltip.
- **Line Plate:** each agent carries a short code like a train line (`perf-check` → `PC`, `triage` → `TRI`): `24px` tall carbon plate with paper `800` caps, `2px` radius. Red when the agent needs you, Transit Blue while it works, outlined slate when paused. The agent page repeats it at `34px`.
- **Order:** needs you → working → failed → idle → paused → new, then most recent activity.
- **Rows:** `64px` minimum; the whole row is a link; `#FFFBFB` wash on needs-you rows; a new agent arrives with the `1.4s` warm `#FFF6D6` wash.
- **Semaphore Status Mark:** an `8px` sharp square with uppercase bold mono text (`7px` gap): pulsing red `NEEDS YOU`, pulsing blue `WORKING` (`WORKING ×2` when sessions run in parallel), solid red `FAILED` / `TRIPPED`, amber `PAUSED`, emerald `IDLE`, hollow slate `NEW`.

### Board Head: Station Clock and Platform Announcement
- **Station Clock:** `60px` (`46px` mobile) white face, `1.5px` carbon ring, 60 drawn minute ticks (hour bars `2.2` stroke), carbon bar hands, and a Signal Red second hand with a disc tip that sweeps in `58.5s` and holds at 12 until the minute hand jumps. Reduced motion steps once per second; the loop stops while the tab is hidden.
- **Platform Announcement:** One sentence under the headline that says what the board means right now, in strict priority: parked decisions (`1 agent is holding for your call`, Signal Red) → agents whose last session failed (`infra-check failed its last session`, Signal Red) → live work (`2 agents at work`, pulsing blue semaphore) → empty board → `All clear. Nothing needs you.` (emerald semaphore, ink text). A trailing mono detail names the agent heard from last. Text stays ink unless the announcement is an alert.

### Split-Flap Motion
The signature motion. A changed value drops in from its top hinge (`flap`: `clip-path` reveal + `0.22em` drop, `380ms`, `cubic-bezier(0.16, 1, 0.3, 1)`). It fires only on change after first hydration, never on initial load: the announcement sentence and roster state cells whose state moved. An agent new to the roster also gets a single `1.4s` warm `#FFF6D6` wash fading to its resting row color. Every one of these is disabled under `prefers-reduced-motion`.

### End-of-Board Marker
A `24px × 2px` carbon rule followed by mono `11px` Graphite text (`End of board · 5 agents`) closes the roster so a short board reads as finished rather than empty.

### Line Signal Empty States
Empty states that report a state, rather than teach a command, carry a drawn two-aspect line signal (carbon `26 × 42` plate on a post, two round lamps). An empty roster, and an agent with no conversation yet, leave both lamps dark. The lit lamp flickers on once (`900ms`).

### Tab Signals
The favicon and document title carry board state into the browser tab strip: carbon tile with the red brand square at rest; a blue rail under it while agents are working (`2 running · fleet`); a solid Signal Red tile with a white center square when a decision is parked (`(1) Decision needed · fleet`). Otherwise the title names the place: `perf-check · fleet`, `Memory · fleet`.

### Conversation Track
An agent's sessions read as one conversation drawn as a vertical railway line: a `50px` mono time gutter, a `22px` track with a `2px` rule (Transit Blue while that session is live), then content.
- **Stops:** a session start is a `14px` hollow station square with a title (`Session started`, `Scheduled session`, `Handoff · ask`, `New session`) and its reason (`first session`, `idle for 3h`, `you wrote while another session was working`), above the briefing summary (`Carried over the last 20 messages, knows about 1 session running alongside, loaded memory`) and closed by a dashed rule. Session IDs appear only in Details › Sessions. Memory writes are a `10px` carbon square with a paper inset ring (`Saved to memory` in ink, path, the note); no hue, because a memory write is neither health nor motion. Compaction is an `18 × 4px` slate bar (`Context compacted`, tokens summarized). Failures are a red square; a live session ends in a pulsing blue square with `Working 42s` and a Danger `Stop` button.
- **Messages:** `You` sits in a white ruled bubble (hollow square node); the agent's words render as Markdown with no bubble (solid `6px` node). Speaker labels are `11px` uppercase. A reply to a question quotes the question above it.
- **Tool Calls:** a `6 × 2px` tick on the line and one mono row: an SVG chevron (rotates `90°` when open), bold tool name, primary parameter (command, path, pattern, URL) ellipsized, and an `ERROR` flag in red when the result failed. Expanding shows `Parameters` as syntax-colored JSON and the paired `Result` in a carbon well. Open state survives live refreshes. The `Tool calls` switch (or `t`) hides tool rows and check noise; the choice persists.
- **Raw Output:** consecutive stdout or stderr lines group into one white mono block (`260px` max, scrolls); stderr gets a faint red wash.
- **Scroll:** sticks to the bottom on refresh only when the reader was already there; `Show earlier sessions` loads 30 more; deep links scroll to and flash a session.

### Composer
Pinned at the bottom: a white box with an auto-growing textarea (to `220px`); Enter sends, Shift+Enter breaks a line. Repo agents add a `Send / Ask / Design` segmented control. A sent message appears at once with a dashed border (`You · sending`) until the real event lands. A message never interrupts a running session: it continues the latest idle session or starts a parallel one.

### Side Panel: Details and Memory
- **Details:** an `About` ledger (state, kind, harness emblem and model, schedule and next run, repo path or delivery, guardrails with calibration evidence, usage, notes path) with actions (`Start a session now`, `Pause` / `Resume schedule`, `Apply calibrated guardrails`, `Edit definition` in place), then a `Sessions` history table (started, how, status, time, cost, and `Log`, which toggles the raw log in a carbon well) whose rows jump to that session in the conversation. Repo agents get a quiet-destructive `Remove repo`.
- **Memory:** this agent only: its notes file rendered as Markdown with in-place Edit and Save, then its metric charts, then a dashed link card to the Memory page (`Every session also reads shared memory…` / `Open Memory`).

### Memory Page
- **Index:** a search field, then groups in fixed order: `About you` (`MEMORY.md`), `Daily logs` (newest first, `Today` by name, older days as `Mon, Dec 7`), `Agent notes` (by agent name), `Charts`. Each item is a `13px` row with its size in mono on the right (`empty` when there is nothing yet); the open file inverts to Carbon Ink. About you and today's log are always listed, even before they exist.
- **Search:** results replace the groups as you type: path in mono over a slate snippet; `Nothing in memory mentions "…"` when empty.
- **Document:** the same panel as an agent's notes: title (`About you`, `Daily log · Mon, Dec 7`, `perf-check notes`), path in mono, rendered Markdown, in-place Edit with Save and Cancel. Agent notes add an `Open <agent>` button.
- **Live:** when anything writes to memory (an agent, another tab), the open page and any open Memory panel refetch; an edit in progress is never overwritten.

## Do's and Don'ts

### Do:
- **Do** keep Signal Red (`#D62828`) exclusive to parked human decisions, failures, tripped circuits, error toasts, and the `10px` brand mark.
- **Do** render every numeric column, timestamp, ID, token count, and cost in tabular monospace (`font-variant-numeric: tabular-nums`) and right-align numeric table columns.
- **Do** place pending human-decision gates at the top of the roster, and inline in the agent's conversation, with direct one-click option buttons and a custom reply field that preserves draft text across live SSE refreshes.
- **Do** separate surfaces with tonal plane stepping (`#F7F7F5` → `#ECECE8` → `#FFFFFF`), `1px` hairline rules (`#D4D4CD` / `#E5E5DF`), and `2px` top semantic rules (`#141517` or `#D62828`).
- **Do** preserve `0px` sharp corners on structural containers and semaphore squares, using `2px` radius strictly on interactive controls and chips.
- **Do** honor `@media (prefers-reduced-motion: reduce)` by disabling semaphore pulses and transitions.

### Don't:
- **Don't** turn the workspace canvas into a dark-mode dashboard; keep `#141517` bounded to the sticky top command bar, line plates, and the carbon wells for tool parameters and raw logs.
- **Don't** apply drop shadows to tables, panels, metric cards, or decision gates; shadows belong only on the transient toast and the side panel when it floats as a sheet.
- **Don't** add eyebrow kickers above headings, colored left/right accent stripes on cards, nested cards inside cards, or rounded pill radii (`>2px`) on controls or badges.
- **Don't** use emoji or raw Unicode glyphs as UI icons; draw crisp minimal inline SVGs (`1.6–2px` stroke) or geometric semaphore squares.
- **Don't** use Signal Red for decorative links, active healthy runs, or neutral badges—use Transit Blue (`#1D4ED8`) for active motion/links and Signal Emerald (`#157A4B`) for healthy completion.
- **Don't** break live SSE ergonomics by wiping in-progress form inputs or forcing scroll jumps when the operator has scrolled up in a conversation.
