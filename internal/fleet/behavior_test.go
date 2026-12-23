package fleet

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSuggestGuardrailsBehavior(t *testing.T) {
	t.Parallel()
	aid, _ := ParseAgentID("worker")

	if _, err := SuggestGuardrails(aid, []SessionRecord{{Status: StatusFailed}}, 60); err == nil {
		t.Fatal("expected error when no completed sessions exist")
	}

	durLow := int64(2500) // 3s -> 3x=9s -> clamped to 180s
	costSmall := 0.123
	s1 := SessionRecord{Status: StatusCompleted, DurationMS: &durLow, Turns: 2, CostUSD: &costSmall}
	got, err := SuggestGuardrails(aid, []SessionRecord{s1, {Status: StatusFailed}}, 90)
	if err != nil {
		t.Fatalf("SuggestGuardrails low: %v", err)
	}
	if got.SampleSessions != 1 || got.MaxObservedDurationSec != 3 || got.Suggested.TimeoutSecs != 180 {
		t.Fatalf("unexpected low suggestion: %+v", got)
	}
	if got.Suggested.MaxTurns == nil || *got.Suggested.MaxTurns != 10 {
		t.Fatalf("expected floor max_turns=10, got %v", got.Suggested.MaxTurns)
	}
	if got.Suggested.MaxBudgetUSD == nil || *got.Suggested.MaxBudgetUSD != 0.31 {
		t.Fatalf("expected budget 0.31, got %v", got.Suggested.MaxBudgetUSD)
	}

	// Huge duration clamps at 7200s, NaN/Inf/zero costs ignored, high turns doubled.
	durHuge := int64(5_000_000)
	nanCost := math.NaN()
	infCost := math.Inf(1)
	s2 := SessionRecord{Status: StatusCompleted, DurationMS: &durHuge, Turns: 14, CostUSD: &nanCost}
	s3 := SessionRecord{Status: StatusCompleted, CostUSD: &infCost}
	gotHigh, err := SuggestGuardrails(aid, []SessionRecord{s2, s3}, 45)
	if err != nil {
		t.Fatalf("SuggestGuardrails high: %v", err)
	}
	if gotHigh.Suggested.TimeoutSecs != 7200 {
		t.Fatalf("expected 7200s ceiling, got %d", gotHigh.Suggested.TimeoutSecs)
	}
	if gotHigh.Suggested.MaxTurns == nil || *gotHigh.Suggested.MaxTurns != 28 {
		t.Fatalf("expected 28 turns, got %v", gotHigh.Suggested.MaxTurns)
	}
	if gotHigh.Suggested.MaxBudgetUSD != nil {
		t.Fatalf("expected nil budget when costs are NaN/Inf, got %v", *gotHigh.Suggested.MaxBudgetUSD)
	}

	// Completed session without duration falls back to 60s baseline.
	gotNoDur, err := SuggestGuardrails(aid, []SessionRecord{{Status: StatusCompleted}}, 30)
	if err != nil {
		t.Fatalf("SuggestGuardrails no-dur: %v", err)
	}
	if gotNoDur.MaxObservedDurationSec != 60 || gotNoDur.Suggested.TimeoutSecs != 180 {
		t.Fatalf("unexpected no-duration suggestion: %+v", gotNoDur)
	}
}

func TestResolvePathsFromLookupAndExpandTilde(t *testing.T) {
	t.Parallel()
	homeDir, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir: %v", err)
	}

	if got, err := ExpandTilde("~"); err != nil || got != homeDir {
		t.Fatalf("ExpandTilde(~) = %q, %v", got, err)
	}
	if got, err := ExpandTilde("~/sub/dir"); err != nil || got != filepath.Join(homeDir, "sub", "dir") {
		t.Fatalf("ExpandTilde(~/sub/dir) = %q, %v", got, err)
	}
	if got, err := ExpandTilde("/abs/path"); err != nil || got != "/abs/path" {
		t.Fatalf("ExpandTilde(/abs/path) = %q, %v", got, err)
	}
	if _, err := ExpandTilde("/bad\x00path"); err == nil {
		t.Fatal("expected error for NUL byte in path")
	}

	// Default resolution (no env vars set).
	def, err := ResolvePathsFromLookup(func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatalf("default ResolvePathsFromLookup: %v", err)
	}
	if def.WebPort != DefaultWebPort || def.WebPortFromEnv || def.AgentsDirEnvSet {
		t.Fatalf("unexpected defaults: %+v", def)
	}

	// Full overrides including tilde expansion and explicit port.
	env := map[string]string{
		"FLEET_HOME":         "~/my-fleet",
		"FLEET_AGENTS_DIR":   "~/custom-agents",
		"FLEET_ADMIN_SOCKET": "/tmp/custom-admin.sock",
		"FLEET_AGENT_SOCKET": "/tmp/custom-agent.sock",
		"FLEET_PORT":         "8123",
	}
	ov, err := ResolvePathsFromLookup(func(k string) (string, bool) { v, ok := env[k]; return v, ok })
	if err != nil {
		t.Fatalf("override ResolvePathsFromLookup: %v", err)
	}
	if ov.Home != filepath.Join(homeDir, "my-fleet") ||
		ov.AgentsDir != filepath.Join(homeDir, "custom-agents") ||
		!ov.AgentsDirEnvSet ||
		ov.AdminSocket != "/tmp/custom-admin.sock" ||
		ov.AgentSocket != "/tmp/custom-agent.sock" ||
		ov.WebPort != 8123 || !ov.WebPortFromEnv {
		t.Fatalf("unexpected overridden paths: %+v", ov)
	}

	// Invalid port and NUL bytes rejected.
	if _, err := ResolvePathsFromLookup(func(k string) (string, bool) {
		if k == "FLEET_PORT" {
			return "not-a-port", true
		}
		return "", false
	}); err == nil {
		t.Fatal("expected error on invalid FLEET_PORT")
	}
	for _, key := range []string{"FLEET_HOME", "FLEET_AGENTS_DIR", "FLEET_ADMIN_SOCKET", "FLEET_AGENT_SOCKET"} {
		if _, err := ResolvePathsFromLookup(func(k string) (string, bool) {
			if k == key {
				return "bad\x00val", true
			}
			return "", false
		}); err == nil {
			t.Fatalf("expected error on NUL in %s", key)
		}
	}
}

func TestBriefingOverviewRedactionToolOneLinerAndConversationLines(t *testing.T) {
	t.Parallel()
	aid, _ := ParseAgentID("ops")
	otherID, _ := ParseAgentID("worker")
	r1, _ := ParseRoutineID("patrol")
	repo := "/src/app"
	failed := StatusFailed

	overview := buildFleetOverviewSection(BriefingInput{
		FleetAgents: []FleetAgentBriefingItem{
			{
				Name:             otherID,
				Kind:             AgentKindWorkspace,
				Repo:             &repo,
				Routines:         []RoutineID{r1},
				RunningSessions:  2,
				Paused:           true,
				TrippedRoutines:  1,
				PendingQuestions: 3,
				LastStatus:       &failed,
			},
		},
	})
	for _, want := range []string{"## Fleet agents", "`worker`", "repo /src/app", "routines: patrol", "2 running", "paused", "1 tripped", "3 waiting", "last: failed"} {
		if !strings.Contains(overview, want) {
			t.Fatalf("overview missing %q:\n%s", want, overview)
		}
	}
	if buildFleetOverviewSection(BriefingInput{}) != "" {
		t.Fatal("expected empty overview when no agents")
	}

	// Secret redaction in inline tool summaries.
	redacted := redactInlineSecrets("curl flt_abc sk-123 ghp_456 gho_789 github_pat_000 token=s3cr3t password=pw safe=ok")
	for _, leaked := range []string{"flt_abc", "sk-123", "ghp_456", "gho_789", "github_pat_000", "s3cr3t", "pw"} {
		if strings.Contains(redacted, leaked) {
			t.Fatalf("secret %q leaked in %q", leaked, redacted)
		}
	}
	if !strings.Contains(redacted, "safe=ok") || !strings.Contains(redacted, "token=<REDACTED>") {
		t.Fatalf("unexpected redaction output: %q", redacted)
	}
	if redactInlineSecrets("   ") != "" {
		t.Fatal("expected empty string for whitespace-only redaction input")
	}

	if got := toolOneLiner("Bash", json.RawMessage(`{"command":"export token=abc && echo ok"}`)); !strings.Contains(got, "Bash:") || strings.Contains(got, "abc") {
		t.Fatalf("unexpected toolOneLiner: %q", got)
	}
	if got := toolOneLiner("Read", nil); got != "Read" {
		t.Fatalf("expected bare tool name, got %q", got)
	}

	// ConversationLines covers all event kinds and deduplicates identical assistant/result text.
	events := []SessionEvent{
		{Event: SessionEventKind{Kind: EventTrigger, Trigger: string(TriggerSchedule)}},
		{Event: SessionEventKind{Kind: EventUser, Text: "status?"}},
		{Event: SessionEventKind{Kind: EventAnswer, Answer: "proceed"}},
		{Event: SessionEventKind{Kind: EventTool, Name: "Read", Input: json.RawMessage(`{"file_path":"/tmp/a"}`)}},
		{Event: SessionEventKind{Kind: EventMemory, Text: "remembered fact"}},
		{Event: SessionEventKind{Kind: EventAssistant, Text: "  "}},
		{Event: SessionEventKind{Kind: EventAssistant, Text: "all good"}},
		{Event: SessionEventKind{Kind: EventResult, Text: "all good"}},
		{Event: SessionEventKind{Kind: EventResult, Text: "final summary"}},
		{Event: SessionEventKind{Kind: EventStdout, Text: "ignored stdout"}},
	}
	lines := ConversationLines(events)
	joined := strings.Join(lines, "\n")
	for _, want := range []string{
		"(session started by its schedule)",
		"you: status?",
		"you (answering a question): proceed",
		"agent ran Read: /tmp/a",
		"agent saved to memory: remembered fact",
		"agent: all good",
		"agent: final summary",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("ConversationLines missing %q:\n%s", want, joined)
		}
	}
	if strings.Count(joined, "all good") != 1 {
		t.Fatalf("expected deduplicated result matching assistant text:\n%s", joined)
	}
	_ = aid
}

func TestBriefingTailClippingToolCollapsingIndexAndNotifications(t *testing.T) {
	t.Parallel()
	aid, _ := ParseAgentID("my-app")

	// Build a >5000-char append-only notes file with a curated preamble + timestamped bullets.
	var notes strings.Builder
	notes.WriteString("# Agent Notes: my-app\nPinned rule: never mutate prod DB.\n\n")
	for i := range 90 {
		fmt.Fprintf(&notes, "- 2026-10-%02d 12:00 UTC — historical entry number %d with padding text to exceed four thousand characters\n", (i%28)+1, i)
	}
	notes.WriteString("- 2026-12-13 21:00 UTC — LATEST_CRITICAL_CURSOR_999\n")

	// Build a purely curated doc > 4000 chars (no timestamped bullets).
	curated := "TOP_CURATED_ANCHOR\n" + strings.Repeat("middle curated text line\n", 220) + "BOTTOM_CURATED_ANCHOR"
	clippedCurated := ClipMemoryForBriefing(curated, 1200)
	if !strings.Contains(clippedCurated, "TOP_CURATED_ANCHOR") || !strings.Contains(clippedCurated, "BOTTOM_CURATED_ANCHOR") {
		t.Fatalf("curated briefing clip dropped head or tail:\n%s", clippedCurated)
	}

	// Daily log tail clipping retains newest entries.
	daily := strings.Repeat("- 2026-12-13 01:00 UTC — old log entry\n", 120) + "- 2026-12-13 23:55 UTC — NEWEST_DAILY_ENTRY\n"
	clippedDaily := ClipTailChars(daily, 400)
	if !strings.Contains(clippedDaily, "NEWEST_DAILY_ENTRY") || strings.Contains(clippedDaily, "01:00 UTC — old log entry\n- 2026-12-13 01:00 UTC — old log entry\n- 2026-12-13 01:00 UTC — old log entry\n- 2026-12-13 01:00 UTC — old log entry\n- 2026-12-13 01:00 UTC — old log entry\n- 2026-12-13 01:00 UTC — old log entry\n- 2026-12-13 01:00 UTC — old log entry\n- 2026-12-13 01:00 UTC — old log entry\n- 2026-12-13 01:00 UTC — old log entry\n- 2026-12-13 01:00 UTC — old log entry\n") {
		t.Fatalf("ClipTailChars did not preserve newest daily entry:\n%s", clippedDaily)
	}

	// Build a tool-heavy session with 25 consecutive tools between spoken messages.
	var events []SessionEvent
	for i := range 20 {
		events = append(events, SessionEvent{Event: SessionEventKind{Kind: EventUser, Text: fmt.Sprintf("spoken-msg-%d", i)}})
		if i == 10 {
			for j := range 25 {
				events = append(events, SessionEvent{Event: SessionEventKind{
					Kind:  EventTool,
					Name:  "Read",
					Input: json.RawMessage(fmt.Sprintf(`{"file_path":"/tmp/f%d.go"}`, j)),
				}})
			}
		}
	}

	otherAgent := AgentID("ops")
	b := BuildBriefing(BriefingInput{
		AgentID:          aid,
		CurrentSessionID: NewSessionID(),
		AgentNotesPath:   string(MemoryPathForAgent(aid)),
		AgentNotes:       notes.String(),
		AgentMemoryIndex: []MemoryFileSummary{
			{Path: "agents/my-app/progress-auth.md", Scope: "agent:my-app", Bytes: 512},
		},
		RecentNotifications: []NotificationRecord{
			{
				ID:             NewNotificationID(),
				AgentID:        &otherAgent,
				Source:         NotifySourceDaemon,
				DeliveryStatus: DeliveryFailed,
				Body:           "Already alerted about disk usage",
				CreatedAt:      NewTimestamp(time.Date(2026, 12, 13, 20, 0, 0, 0, time.UTC)),
			},
		},
		RecentSessions: []SessionWithEvents{{
			Session: SessionRecord{ID: NewSessionID(), AgentID: aid, Status: StatusCompleted},
			Events:  events,
		}},
	})

	for _, want := range []string{
		"Pinned rule: never mutate prod DB.",
		"LATEST_CRITICAL_CURSOR_999",
		"### Your topic & progress files",
		"`agents/my-app/progress-auth.md` (512 B)",
		"## Already reported to the user",
		"Already alerted about disk usage",
		"delivery failed",
		"agent ran 25 tools (Read: /tmp/f0.go, …, Read: /tmp/f24.go)",
		"you: spoken-msg-0",
		"you: spoken-msg-19",
	} {
		if !strings.Contains(b.Text, want) {
			t.Fatalf("briefing missing %q:\n%s", want, b.Text)
		}
	}
	if b.CarriedMessages != BriefingMessages {
		t.Fatalf("expected %d carried spoken messages despite 25 tool calls, got %d", BriefingMessages, b.CarriedMessages)
	}
	if got := CountSpokenLines(events); got != 20 {
		t.Fatalf("CountSpokenLines = %d, want 20", got)
	}
}

func TestMemoryAccessPoliciesAndTopicSubfileAuth(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

	if m, err := ParseMemoryAccess("read-only"); err != nil || m != MemoryReadOnly {
		t.Fatalf("ParseMemoryAccess read-only = %q, %v", m, err)
	}
	if m, err := ParseMemoryAccess("append-only"); err != nil || m != MemoryAppendOnly {
		t.Fatalf("ParseMemoryAccess append-only = %q, %v", m, err)
	}
	if _, err := ParseMemoryAccess("bogus"); !IsKind(err, ErrInvalidInput) {
		t.Fatalf("expected invalid input for bogus memory access, got %v", err)
	}

	subPath, err := ParseRelMemoryPath("agents/my-app/progress-auth.md")
	if err != nil {
		t.Fatalf("ParseRelMemoryPath subfile: %v", err)
	}
	if subPath.Scope() != "agent:my-app" {
		t.Fatalf("expected scope agent:my-app, got %q", subPath.Scope())
	}
	if owner, ok := AgentMemoryOwner(subPath); !ok || owner != "my-app" {
		t.Fatalf("AgentMemoryOwner = %q, %v", owner, ok)
	}

	appRW := AgentCaller(SessionAuth{SessionID: NewSessionID(), AgentID: "my-app", MemoryAccess: MemoryReadWrite})
	if err := appRW.AuthorizeMemoryOp(subPath, MemoryWriteReplace, now); err != nil {
		t.Fatalf("own topic subfile replace failed: %v", err)
	}
	if err := appRW.AuthorizeMemoryOp(MemoryPathForAgent("other"), MemoryWriteReplace, now); !IsKind(err, ErrForbidden) {
		t.Fatalf("other agent memory write should be forbidden, got %v", err)
	}

	appAppend := AgentCaller(SessionAuth{SessionID: NewSessionID(), AgentID: "my-app", MemoryAccess: MemoryAppendOnly})
	if err := appAppend.AuthorizeMemoryOp(MemoryPathForAgent("my-app"), MemoryWriteAppend, now); err != nil {
		t.Fatalf("append-only session should allow append: %v", err)
	}
	if err := appAppend.AuthorizeMemoryOp(MemoryPathForAgent("my-app"), MemoryWriteReplace, now); !IsKind(err, ErrForbidden) {
		t.Fatalf("append-only session must forbid replace, got %v", err)
	}

	appRO := AgentCaller(SessionAuth{SessionID: NewSessionID(), AgentID: "my-app", MemoryAccess: MemoryReadOnly})
	if err := appRO.AuthorizeMemoryOp(MemoryPathForAgent("my-app"), MemoryWriteAppend, now); !IsKind(err, ErrForbidden) {
		t.Fatalf("read-only session must forbid append, got %v", err)
	}

	opsCurator := AgentCaller(SessionAuth{
		SessionID:    NewSessionID(),
		AgentID:      "ops",
		Capabilities: []AgentCapability{CapDispatchAgents, CapWriteSharedMemory},
	})
	if err := opsCurator.AuthorizeMemoryOp(subPath, MemoryWriteReplace, now); err != nil {
		t.Fatalf("ops curator should curate workspace agent memory: %v", err)
	}
}

func TestAgentValidationRoutineTemplatesAndSessionEvents(t *testing.T) {
	t.Parallel()

	// validateOptToken edge cases.
	validTok := "claude-sonnet-4"
	if err := validateOptToken("model", nil); err != nil {
		t.Fatalf("nil opt token: %v", err)
	}
	if err := validateOptToken("model", &validTok); err != nil {
		t.Fatalf("valid opt token: %v", err)
	}
	for _, bad := range []string{"", "   ", "--flag", "has space", "ctrl\nchar", strings.Repeat("a", 129)} {
		v := bad
		if err := validateOptToken("model", &v); err == nil {
			t.Fatalf("expected error for invalid token %q", bad)
		}
	}

	// validateEnvEntry edge cases.
	if err := validateEnvEntry("APP_ENV", "prod"); err != nil {
		t.Fatalf("valid env entry: %v", err)
	}
	for _, tc := range []struct{ k, v string }{
		{"", "1"},
		{"1BAD", "1"},
		{"BAD-KEY", "1"},
		{strings.Repeat("A", 129), "1"},
		{"PATH", "/tmp"},
		{"FLEET_RUN_TOKEN", "x"},
		{"GOOD_KEY", "bad\x00val"},
	} {
		if err := validateEnvEntry(tc.k, tc.v); err == nil {
			t.Fatalf("expected error for env %q=%q", tc.k, tc.v)
		}
	}

	// All built-in routine templates validate cleanly.
	rid, _ := ParseRoutineID("check")
	templates := []RoutineTemplate{
		RoutineTemplateIssueTriage,
		RoutineTemplatePerfMonitor,
		RoutineTemplateInfraMonitor,
		RoutineTemplateRetro,
		RoutineTemplatePatrol,
		RoutineTemplateDefault,
	}
	for _, tpl := range templates {
		def := BuildTemplateRoutine(rid, tpl, nil, nil, "/tmp/routines")
		if err := def.Meta.Validate(); err != nil {
			t.Fatalf("template %s produced invalid routine: %v", tpl, err)
		}
		// Asking for no schedule must not fall back to the template's.
		blank := " "
		if manual := BuildTemplateRoutine(rid, tpl, &blank, nil, "/tmp/routines"); manual.Meta.Schedule != nil {
			t.Fatalf("template %s scheduled a manual routine at %q", tpl, *manual.Meta.Schedule)
		}
	}

	// All TriggerKind human labels.
	for _, tk := range []TriggerKind{
		TriggerManual, TriggerCalibration, TriggerSchedule, TriggerOneShot,
		TriggerTelegram, TriggerResume, TriggerRetro, TriggerHandoff, TriggerMessage, TriggerKind("custom_x"),
	} {
		if tk.HumanLabel() == "" {
			t.Fatalf("empty human label for %q", tk)
		}
	}

	// SessionStatus transition table sanity.
	if !StatusQueued.CanTransitionTo(StatusRunning) || StatusSkipped.CanTransitionTo(StatusRunning) {
		t.Fatal("unexpected session transition table result")
	}

	// MarshalJSON covers every SessionEventKind variant.
	qid, _ := ParseQuestionID("q-1")
	toolID := "t1"
	preTok := int64(42000)
	resetReason := "idle"
	variants := []SessionEventKind{
		{Kind: EventUser, Text: "hi"},
		{Kind: EventAnswer, QuestionID: qid, Question: "ok?", Answer: "yes"},
		{Kind: EventTrigger, Trigger: "manual", Prompt: "go"},
		{Kind: EventBriefing, Summary: "brief", CarriedMessages: 2, ResetReason: &resetReason},
		{Kind: EventTool, ID: &toolID, Name: "Bash", Input: json.RawMessage(`{"command":"ls"}`)},
		{Kind: EventToolResult, ToolUseID: &toolID, Text: "out", IsError: false, Chars: 3},
		{Kind: EventCompaction, Trigger: "auto", PreTokens: &preTok},
		{Kind: EventMemory, Path: "MEMORY.md", Text: "saved"},
		{Kind: EventPreCheck, Output: "ok"},
		{Kind: EventPostCheck, Output: "passed"},
		{Kind: SessionEventType("unknown_ext"), Text: "fallback"},
	}
	for _, ev := range variants {
		raw, err := json.Marshal(ev)
		if err != nil {
			t.Fatalf("MarshalJSON(%s): %v", ev.Kind, err)
		}
		var roundTrip SessionEventKind
		if err := json.Unmarshal(raw, &roundTrip); err != nil {
			t.Fatalf("Unmarshal(%s): %v", ev.Kind, err)
		}
		if roundTrip.Kind != ev.Kind {
			t.Fatalf("round-trip kind mismatch: got %q want %q", roundTrip.Kind, ev.Kind)
		}
	}
}

func TestSnapshotFromRoutineClampsReportDeliveryToReadonly(t *testing.T) {
	t.Parallel()

	repo := "/tmp/gs"
	laneAgent := BuildTemplateAgent("gs", TemplateWorkspace, HarnessClaude, &repo, nil, "/tmp/agents")
	laneAgent.Meta.Workspace = WorkspaceLane
	laneAgent.Meta.Delivery = DeliveryPR

	reportDelivery := DeliveryReport
	prDelivery := DeliveryPR
	infraRoutine := RoutineDef{
		Meta: RoutineMeta{
			Name:     "infra",
			Delivery: &reportDelivery,
			Overlap:  OverlapSkip,
		},
		Instructions: "Check AWS prod health.",
	}
	issuesRoutine := RoutineDef{
		Meta: RoutineMeta{
			Name:     "issues",
			Delivery: &prDelivery,
			Overlap:  OverlapSkip,
		},
		Instructions: "Triage GitHub issues.",
	}

	infraSnap := SnapshotFromRoutine(laneAgent, infraRoutine)
	if infraSnap.Delivery != DeliveryReport || infraSnap.WorkspacePolicy != WorkspaceReadonly {
		t.Fatalf("report routine on lane agent = delivery:%s workspace:%s, want report/readonly", infraSnap.Delivery, infraSnap.WorkspacePolicy)
	}

	issuesSnap := SnapshotFromRoutine(laneAgent, issuesRoutine)
	if issuesSnap.Delivery != DeliveryPR || issuesSnap.WorkspacePolicy != WorkspaceLane {
		t.Fatalf("pr routine on lane agent = delivery:%s workspace:%s, want pr/lane", issuesSnap.Delivery, issuesSnap.WorkspacePolicy)
	}

	mainAgent := laneAgent
	mainAgent.Meta.Workspace = WorkspaceMain
	mainAgent.Meta.Delivery = DeliveryMain
	mainInfraSnap := SnapshotFromRoutine(mainAgent, infraRoutine)
	if mainInfraSnap.WorkspacePolicy != WorkspaceReadonly {
		t.Fatalf("report routine on main agent = workspace:%s, want readonly", mainInfraSnap.WorkspacePolicy)
	}

	// Explicit agent-level workspace:lane with delivery:report is preserved for direct agent runs.
	explicitLaneReport := laneAgent
	explicitLaneReport.Meta.Delivery = DeliveryReport
	directSnap := SnapshotFromAgent(explicitLaneReport, nil)
	if directSnap.WorkspacePolicy != WorkspaceLane {
		t.Fatalf("direct agent snapshot altered explicit workspace policy: got %s, want lane", directSnap.WorkspacePolicy)
	}
}
