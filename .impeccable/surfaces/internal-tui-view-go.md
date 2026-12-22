---
version: 1
slug: "internal-tui-view-go"
primary_target: "internal/tui/view.go"
related_targets: []
---

# Fleet terminal interface

Operate. Matt opens `fleet tui` in a terminal pane both to answer agents' questions and to check what agents have been doing. Dark and light terminals, 80x24 upwards. Choosing and sending stay separate keys, drafts stay with their thread, and hidden characters stay visible.

## Direction contract
- THESIS: The multitrack score in character cells. What happened and what needs an answer share one screen. Refuses the generic list-and-detail terminal layout.
- OWN-WORLD: DESIGN.md's palette. Solid clips on thin tracks, blue active work, vermilion failure marks, and one full-width yellow decision sheet. Agents carry the dashboard's pixel symbols.
- STORY: See which agent stopped and since when, answer it, move to the next. Step back run by run to see what every agent was doing at that moment.
- FIRST VIEWPORT: Counts on top, one track per agent up to a yellow "now" line, the oldest question as a yellow band with its answers, then the queue and the keys that work now. The track start and the question text share a left edge.
- FORM: Shared score with a decision sheet. seed: none (pinned) "1. i agree", replying to the recommendation to build A, The score, borrowing the conversation from C and the small-window form from B.
- FINISH: "unreviewed and undocumented is unfinished; this build ends with the finish review, the verdict, DESIGN.md, and every shipping raster carrying its provenance"
