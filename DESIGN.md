---
name: Fleet
description: A shared timeline for ongoing agent conversations.
colors:
  ink: "#181915"
  yellow: "#FFD52A"
  signal-blue: "#154DDA"
  signal-red: "#BF3018"
  signal-green: "#306032"
  signal-amber: "#845200"
  paper: "#F6F5EF"
  stone: "#EAE9E0"
  white: "#FFFFFF"
  rule: "#C9C8BE"
  ink-2: "#42433D"
  bar-hover: "#393A33"
typography:
  display:
    fontFamily: "Archivo, system-ui, sans-serif"
    fontSize: "clamp(36px, 3vw, 46px)"
    fontWeight: 670
    letterSpacing: "-0.03em"
    lineHeight: 1.1
  body:
    fontFamily: 'Archivo, system-ui, -apple-system, BlinkMacSystemFont, "Segoe UI", Arial, sans-serif'
    fontSize: "14px"
    lineHeight: 1.45
  code:
    fontFamily: '"SF Mono", ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace'
    fontSize: "12px"
rounded:
  control: "4px"
spacing:
  compact: "8px"
  panel: "16px"
  section: "24px"
components:
  button: {backgroundColor: "{colors.white}", textColor: "{colors.ink}", rounded: "{rounded.control}", padding: "7px 13px"}
  button-primary: {backgroundColor: "{colors.ink}", textColor: "{colors.paper}"}
  button-decision: {backgroundColor: "{colors.ink}", textColor: "{colors.white}"}
  button-subtle: {backgroundColor: "{colors.white}", textColor: "{colors.ink-2}"}
  button-danger: {backgroundColor: "{colors.white}", textColor: "{colors.signal-red}"}
  button-dark: {backgroundColor: "#23252A", textColor: "{colors.paper}", padding: "3px 8px"}
  field: {backgroundColor: "{colors.white}", rounded: "{rounded.control}", height: "36px", padding: "0 10px"}
  navigation-current: {backgroundColor: "{colors.bar-hover}", textColor: "{colors.white}", padding: "9px 12px"}
  command: {backgroundColor: "{colors.stone}", typography: "{typography.code}", padding: "4px 9px"}
  question: {backgroundColor: "{colors.yellow}", padding: "24px 28px 24px 122px"}
  clip: {backgroundColor: "{colors.ink}", height: "14px"}
---

# Design System: Fleet

## Overview

**Creative North Star: "The Multitrack Score"**

Give each persistent agent one identity, one conversation and one track. Show named routines as indented tracks under their owner. When collapsed, fold those sessions into the owner’s track exactly once. Put decisions above the score so the operator can answer immediately, then compare sessions across agents.

Keep names and times in place as the pointer moves. A vertical slice through the score shows who worked together.

**Key Characteristics:**
- Black clips on warm ivory
- Yellow questions with inline answers
- Mirrored pixel symbols beside agent names

## Colors

Use blue stripes for active clips, vermilion for failures and outlined yellow for waiting. Pair status labels with distinct shapes, including a diamond for decisions and a square for failures.

## Typography

Serve Archivo Variable locally from assets/dashboard/archivo.woff2 (Fontsource 5.3.1, SIL OFL 1.1 in archivo-LICENSE.txt). Widen and slant the Fleet wordmark (113%, −10°). Set page titles at 88% width and weight 670. On phones use 32px for Agents, 28px for Memory and 20px for the workspace name. Use weight 630 for panel headings. Keep questions at 92% width. Use monospace for the time axis, commands and logs.

## Layout

Keep Agents, decisions, Memory and the Conversations menu in a sticky black masthead (58px). Give the timeline 42% of the roster width on large screens and 38% from 721px to 1150px.

At 1100px and below, Details and Memory overlay the conversation, name the agent and hide Wider. Stack question controls below the prompt at 960px. At 720px and below, use compact navigation and place each track beneath its agent.

## Elevation & Depth

Fine rules divide a single flat score. Shadows separate floating menus, panels and dialogs from the page.

## Shapes

Use a saved square image when available. Otherwise mirror a hash of the agent name across a 7×7 pixel grid. Repeat the same symbol in the roster, question and conversation. Keep clips and the yellow question sheet square at the corners.

## Components

- **Decisions** pair a solid black first choice with outlined alternatives and a free reply field.
- **Timeline** offers one, six or 24 hours. Stack overlapping clips. Select a clip to open its session or activate the track to browse a list.
- **Playhead** follows the pointer in blue. Highlight matching names and the inspected time in yellow. Keep the orange Now line fixed at the right edge.

## Do's and Don'ts

- Do align every track to the same time scale.
- Don't reorder rows while inspecting a moment.
