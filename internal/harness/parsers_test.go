package harness

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/mbriggs/fleet/internal/fleet"
)

func TestClaudeParserAssistantToolResultAndCostDelta(t *testing.T) {
	t.Parallel()
	p := For(fleet.HarnessClaude).NewParser(PriorUsage{CostUSD: 0.50})

	// Assistant message with text + tool_use (including missing name fallback).
	out := p.ParseLine(`{"type":"assistant","message":{"content":[{"type":"text","text":"Working on it"},{"type":"tool_use","id":"tu1","name":"Bash","input":{"command":"ls"}},{"type":"tool_use","input":{}}]}}`)
	if len(out.Events) != 3 {
		t.Fatalf("expected 3 events, got %+v", out.Events)
	}
	if out.Events[0].Kind != fleet.EventAssistant || out.Events[1].Name != "Bash" || out.Events[2].Name != "tool" {
		t.Fatalf("unexpected assistant events: %+v", out.Events)
	}

	// User tool_result with string content and array content.
	u1 := p.ParseLine(`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tu1","content":"ok output"},{"type":"tool_result","tool_use_id":"tu2","is_error":true,"content":[{"text":"line1"},{"text":"line2"}]}]}}`)
	if len(u1.Events) != 2 || u1.Events[0].Text != "ok output" || u1.Events[1].Text != "line1\nline2" || !u1.Events[1].IsError {
		t.Fatalf("unexpected tool_result events: %+v", u1.Events)
	}
	if extractToolResultText(nil) != "" || extractToolResultText(json.RawMessage(`123`)) != "" {
		t.Fatal("expected empty string on missing or non-string/array tool result")
	}
	if extractMessageContentArray(map[string]json.RawMessage{}) != nil {
		t.Fatal("expected nil on missing message")
	}
	if extractMessageContentArray(map[string]json.RawMessage{"message": json.RawMessage(`"bad"`)}) != nil {
		t.Fatal("expected nil on non-object message")
	}
	if extractMessageContentArray(map[string]json.RawMessage{"message": json.RawMessage(`{"content":"not-array"}`)}) != nil {
		t.Fatal("expected nil on non-array content")
	}

	// Result using model_usage_since_last_result delta.
	r1 := p.ParseLine(`{"type":"result","result":"done","num_turns":3,"model_usage_since_last_result":{"sonnet":{"costUSD":0.12},"haiku":{"costUSD":0.03}},"usage":{"input_tokens":100,"cache_creation_input_tokens":20,"cache_read_input_tokens":5,"output_tokens":40}}`)
	if !r1.TurnCompleted || r1.FinalSummary == nil || *r1.FinalSummary != "done" {
		t.Fatalf("unexpected result summary: %+v", r1)
	}
	if r1.UsageDelta.CostUSD == nil || *r1.UsageDelta.CostUSD < 0.149 || *r1.UsageDelta.CostUSD > 0.151 {
		t.Fatalf("expected delta cost 0.15, got %v", r1.UsageDelta.CostUSD)
	}
	if r1.UsageDelta.InputTokens != 125 || r1.UsageDelta.OutputTokens != 40 || r1.UsageDelta.Turns != 3 {
		t.Fatalf("unexpected usage: %+v", r1.UsageDelta)
	}

	// Fallback total_cost_usd subtracts cumulative priorCostUSD (0.50 + 0.15 = 0.65).
	r2 := p.ParseLine(`{"type":"result","total_cost_usd":0.85,"num_turns":1}`)
	if r2.UsageDelta.CostUSD == nil || *r2.UsageDelta.CostUSD < 0.199 || *r2.UsageDelta.CostUSD > 0.201 {
		t.Fatalf("expected delta 0.20 from total_cost_usd, got %v", r2.UsageDelta.CostUSD)
	}
}

func TestAgyParserStepUpdatesAndApprovalRequests(t *testing.T) {
	t.Parallel()
	p := For(fleet.HarnessAgy).NewParser(PriorUsage{})

	// Active tool step update with conversation_id and step_index.
	tOut := p.ParseLine(`{"type":"step_update","step_update":{"conversation_id":"conv-123","step_type":"tool","state":"ACTIVE","tool_name":"Read","step_index":7,"input":{"path":"a.go"}}}`)
	if tOut.SessionID == nil || *tOut.SessionID != "conv-123" {
		t.Fatalf("expected captured conversation_id, got %+v", tOut.SessionID)
	}
	if len(tOut.Events) != 1 || tOut.Events[0].Kind != fleet.EventTool || tOut.Events[0].Name != "Read" || tOut.Events[0].ID == nil || *tOut.Events[0].ID != "7" {
		t.Fatalf("unexpected tool step event: %+v", tOut.Events)
	}

	// Agent response streaming delta (including multibyte UTF-8 truncation boundary safety).
	dOut := p.ParseLine(`{"type":"step_update","step_update":{"step_type":"agent_response","text_delta":"hello 🚀"}}`)
	if len(dOut.Events) != 1 || dOut.Events[0].Kind != fleet.EventAssistantDelta || dOut.Events[0].Text != "hello 🚀" {
		t.Fatalf("unexpected delta event: %+v", dOut.Events)
	}
	if fb := p.FallbackSummary(); fb == nil || !strings.Contains(*fb, "hello") {
		t.Fatalf("expected streamed fallback summary, got %v", fb)
	}

	// Malformed step_update ignored safely.
	_ = p.ParseLine(`{"type":"step_update"}`)
	_ = p.ParseLine(`{"type":"step_update","step_update":"not-an-object"}`)

	// Approval request variants: nested request object, flat request, missing tool_name/input, missing id.
	a1 := p.ParseLine(`{"type":"control_request","request_id":"req-1","request":{"tool_name":"Bash","input":{"command":"git status"}}}`)
	if len(a1.ApprovalRequests) != 1 || a1.ApprovalRequests[0].RequestID != "req-1" || a1.ApprovalRequests[0].ToolName != "Bash" {
		t.Fatalf("unexpected nested approval request: %+v", a1.ApprovalRequests)
	}
	a2 := p.ParseLine(`{"type":"permission_request","id":"req-2","tool_input":{"path":"x"}}`)
	if len(a2.ApprovalRequests) != 1 || a2.ApprovalRequests[0].ToolName != "tool" {
		t.Fatalf("unexpected fallback approval request: %+v", a2.ApprovalRequests)
	}
	a3 := p.ParseLine(`{"type":"control_request","id":"req-3"}`)
	if len(a3.ApprovalRequests) != 1 || string(a3.ApprovalRequests[0].ToolInput) != `{}` {
		t.Fatalf("unexpected empty-input approval request: %+v", a3.ApprovalRequests)
	}
	aMissing := p.ParseLine(`{"type":"control_request"}`)
	if len(aMissing.ApprovalRequests) != 0 {
		t.Fatalf("expected ignored approval without id, got %+v", aMissing.ApprovalRequests)
	}
}

func TestCodexAndScriptParserBranches(t *testing.T) {
	t.Parallel()
	cp := For(fleet.HarnessCodex).NewParser(PriorUsage{})

	m := cp.ParseLine(`{"type":"item.completed","item":{"type":"agent_message","text":"Done!"}}`)
	if m.FinalSummary == nil || *m.FinalSummary != "Done!" || len(m.Events) != 1 || m.Events[0].Kind != fleet.EventAssistant {
		t.Fatalf("unexpected agent_message: %+v", m)
	}
	cmd := cp.ParseLine(`{"type":"item.completed","item":{"type":"command_execution","id":"c1","command":"go test ./..."}}`)
	if len(cmd.Events) != 1 || cmd.Events[0].Kind != fleet.EventTool || cmd.Events[0].Name != "Bash" {
		t.Fatalf("unexpected command_execution: %+v", cmd)
	}
	errEv := cp.ParseLine(`{"type":"item.completed","item":{"type":"error","message":"rate limited"}}`)
	if len(errEv.Events) != 1 || errEv.Events[0].Kind != fleet.EventWarning {
		t.Fatalf("unexpected codex error item: %+v", errEv)
	}
	other := cp.ParseLine(`{"type":"item.completed","item":{"type":"reasoning","text":"thinking"}}`)
	if len(other.Events) != 1 || other.Events[0].Kind != fleet.EventStdout {
		t.Fatalf("unexpected codex default item: %+v", other)
	}
	_ = cp.ParseLine(`{"type":"item.completed"}`)
	_ = cp.ParseLine(`{"type":"item.completed","item":"bad"}`)

	// Script parser directives.
	sp := For(fleet.HarnessScript).NewParser(PriorUsage{})
	ap := sp.ParseLine(`FLEET_APPROVAL_REQUEST={"request_id":"r1","tool_name":"Bash","input":{"command":"ls"}}`)
	if len(ap.ApprovalRequests) != 1 || ap.ApprovalRequests[0].RequestID != "r1" {
		t.Fatalf("unexpected script approval: %+v", ap)
	}
	apDef := sp.ParseLine(`FLEET_APPROVAL_REQUEST={"request_id":"r2"}`)
	if len(apDef.ApprovalRequests) != 1 || apDef.ApprovalRequests[0].ToolName != "tool" || string(apDef.ApprovalRequests[0].ToolInput) != `{}` {
		t.Fatalf("unexpected default script approval: %+v", apDef)
	}
	toolEv := sp.ParseLine(`FLEET_TOOL={"id":"t1","name":"Read","input":{"path":"a.go"}}`)
	if len(toolEv.Events) != 1 || toolEv.Events[0].Kind != fleet.EventTool || toolEv.Events[0].Name != "Read" {
		t.Fatalf("unexpected script tool event: %+v", toolEv)
	}
	toolDef := sp.ParseLine(`FLEET_TOOL={}`)
	if len(toolDef.Events) != 1 || toolDef.Events[0].Name != "tool" {
		t.Fatalf("unexpected default script tool: %+v", toolDef)
	}
	comp := sp.ParseLine(`FLEET_COMPACT`)
	if len(comp.Events) != 1 || comp.Events[0].Kind != fleet.EventCompaction {
		t.Fatalf("unexpected script compact: %+v", comp)
	}
	sid := sp.ParseLine(`FLEET_SESSION_ID=sess-1`)
	if sid.SessionID == nil || *sid.SessionID != "sess-1" {
		t.Fatalf("unexpected script session id: %+v", sid)
	}
	sum := sp.ParseLine(`FLEET_SUMMARY=all done`)
	if sum.FinalSummary == nil || *sum.FinalSummary != "all done" || !sum.TurnCompleted || sum.UsageDelta.Turns != 1 {
		t.Fatalf("unexpected script summary: %+v", sum)
	}
	plain := sp.ParseLine(`plain output line`)
	if len(plain.Events) != 1 || plain.Events[0].Kind != fleet.EventStdout {
		t.Fatalf("unexpected plain script output: %+v", plain)
	}
}

func TestHarnessParsersCaptureErrors(t *testing.T) {
	t.Parallel()

	// Claude result: is_error=true captures ErrorMessage; normal result leaves it nil.
	cp := For(fleet.HarnessClaude).NewParser(PriorUsage{})
	okRes := cp.ParseLine(`{"type":"result","is_error":false,"result":"all good"}`)
	if okRes.ErrorMessage != nil || okRes.FinalSummary == nil || *okRes.FinalSummary != "all good" {
		t.Fatalf("normal claude result should not set ErrorMessage: %+v", okRes)
	}
	errRes := cp.ParseLine(`{"type":"result","is_error":true,"result":"Claude Code can't use your Claude subscription"}`)
	if errRes.ErrorMessage == nil || *errRes.ErrorMessage != "Claude Code can't use your Claude subscription" {
		t.Fatalf("expected claude is_error result to set ErrorMessage, got %+v", errRes)
	}

	// Codex: item error, top-level error, and turn.failed all populate ErrorMessage.
	xp := For(fleet.HarnessCodex).NewParser(PriorUsage{})
	itemErr := xp.ParseLine(`{"type":"item.completed","item":{"type":"error","message":"rate limited"}}`)
	if itemErr.ErrorMessage == nil || *itemErr.ErrorMessage != "rate limited" {
		t.Fatalf("expected codex item error to set ErrorMessage, got %+v", itemErr)
	}
	topErr := xp.ParseLine(`{"type":"error","message":"auth expired"}`)
	if topErr.ErrorMessage == nil || *topErr.ErrorMessage != "auth expired" || len(topErr.Events) != 1 || topErr.Events[0].Kind != fleet.EventError {
		t.Fatalf("expected codex top-level error to set ErrorMessage and EventError, got %+v", topErr)
	}
	turnFail := xp.ParseLine(`{"type":"turn.failed","error":{"message":"context limit exceeded"}}`)
	if turnFail.ErrorMessage == nil || *turnFail.ErrorMessage != "context limit exceeded" || len(turnFail.Events) != 1 || turnFail.Events[0].Kind != fleet.EventError {
		t.Fatalf("expected codex turn.failed to set ErrorMessage and EventError, got %+v", turnFail)
	}
	// Malformed or empty error events are ignored safely.
	_ = xp.ParseLine(`{"type":"error","message":"   "}`)
	_ = xp.ParseLine(`{"type":"error"}`)
	_ = xp.ParseLine(`{"type":"turn.failed"}`)
	_ = xp.ParseLine(`{"type":"turn.failed","error":"not-an-object"}`)

	// Agy: result with is_error=true or explicit error string sets ErrorMessage.
	ap := For(fleet.HarnessAgy).NewParser(PriorUsage{})
	agyFlag := ap.ParseLine(`{"type":"result","result":{"is_error":true,"response":"quota exceeded"}}`)
	if agyFlag.ErrorMessage == nil || *agyFlag.ErrorMessage != "quota exceeded" {
		t.Fatalf("expected agy is_error result to set ErrorMessage, got %+v", agyFlag)
	}
	agyErr := ap.ParseLine(`{"type":"result","result":{"error":"upstream unavailable"}}`)
	if agyErr.ErrorMessage == nil || *agyErr.ErrorMessage != "upstream unavailable" {
		t.Fatalf("expected agy error field to set ErrorMessage, got %+v", agyErr)
	}
}
