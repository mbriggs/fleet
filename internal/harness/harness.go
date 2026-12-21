package harness

import (
	"encoding/json"
	"strings"

	"github.com/mbriggs/fleet/internal/fleet"
)

const (
	maxTailBytes      = 32 * 1024
	maxTailLineChars  = 4000
	maxToolInputBytes = 16 * 1024
)

// RunSpec carries the inputs a harness adapter needs to build a headless command.
type RunSpec struct {
	Instructions    string
	Prompt          string
	Workdir         string
	Model           *string
	Effort          *string
	Permissions     fleet.PermissionMode
	MaxBudgetUSD    *float64
	ExtraArgs       []string
	ResumeSessionID *string
	RuntimeContext  *string
	Message         *string
	TrustProject    bool
	// AgentSocket is the only Unix socket a read-only session may reach, so it can still use the fleet CLI.
	AgentSocket string
}

// CommandSpec is the concrete subprocess invocation produced by an Adapter.
type CommandSpec struct {
	Program          string
	Args             []string
	StdinPayload     *string
	Env              map[string]string
	InteractiveStdin bool
}

// ApprovalRequest represents an interactive tool-approval request emitted by a harness.
type ApprovalRequest struct {
	RequestID string
	ToolName  string
	ToolInput json.RawMessage
	Summary   string
}

// ApprovalDecision is the allow/deny decision written back to a harness's stdin.
type ApprovalDecision struct {
	Allow  bool
	Reason string
}

// PriorUsage carries cumulative usage totals into resumed sessions for delta normalization.
type PriorUsage struct {
	InputTokens  int64
	OutputTokens int64
	CostUSD      float64
	Turns        int64
}

// ParsedOutput is the normalized result of parsing one stdout line from a harness.
type ParsedOutput struct {
	SessionID        *string
	Events           []fleet.SessionEventKind
	UsageDelta       fleet.UsageDelta
	FinalSummary     *string
	ErrorMessage     *string
	ApprovalRequests []ApprovalRequest
	TurnCompleted    bool
}

// OutputParser is a per-session stateful stdout line parser.
type OutputParser interface {
	ParseLine(line string) ParsedOutput
	FallbackSummary() *string
}

// Adapter is implemented by each supported harness (claude, codex, agy, script).
type Adapter interface {
	Kind() fleet.HarnessKind
	BinaryName() string
	Capabilities() fleet.HarnessCapabilities
	BuildHeadless(spec RunSpec) CommandSpec
	BuildInteractiveAttach(sessionID string) CommandSpec
	NewParser(prior PriorUsage) OutputParser
	FormatApprovalResponse(req ApprovalRequest, decision ApprovalDecision) (string, bool)
}

var (
	claudeAdapter Adapter = claudeImpl{}
	codexAdapter  Adapter = codexImpl{}
	agyAdapter    Adapter = agyImpl{}
	scriptAdapter Adapter = scriptImpl{}
)

// For returns the Adapter implementation for kind.
func For(kind fleet.HarnessKind) Adapter {
	switch kind {
	case fleet.HarnessClaude:
		return claudeAdapter
	case fleet.HarnessCodex:
		return codexAdapter
	case fleet.HarnessAgy:
		return agyAdapter
	case fleet.HarnessScript:
		return scriptAdapter
	default:
		return claudeAdapter
	}
}

// FilterExtraArgs strips permission- and sandbox-escalating CLI flags unless permissions is FullAccess.
func FilterExtraArgs(extraArgs []string, permissions fleet.PermissionMode) []string {
	if permissions == fleet.PermissionFullAccess {
		out := make([]string, len(extraArgs))
		copy(out, extraArgs)
		return out
	}

	out := make([]string, 0, len(extraArgs))
	skipNext := false
	for idx, arg := range extraArgs {
		if skipNext {
			skipNext = false
			continue
		}
		lower := strings.ToLower(arg)

		switch lower {
		case "--dangerously-skip-permissions",
			"--allow-dangerously-skip-permissions",
			"--dangerously-bypass-approvals-and-sandbox",
			"--approve-for-me",
			"--yolo",
			"--enable=network_proxy",
			"--disable=network_proxy",
			"--no-sandbox":
			continue
		}

		if hasAnyPrefix(lower,
			"--permission-mode=",
			"--mode=",
			"--tools=",
			"--allowedtools=",
			"--allowed-tools=",
			"--sandbox=",
			"--approval-policy=",
			"--permission-prompt-tool=",
			"--settings=",
		) {
			continue
		}

		switch lower {
		case "--permission-mode",
			"--mode",
			"--tools",
			"--allowedtools",
			"--allowed-tools",
			"--sandbox",
			"--approval-policy",
			"--permission-prompt-tool",
			"--settings":
			skipNext = true
			continue
		}

		if (lower == "--enable" || lower == "--disable") && idx+1 < len(extraArgs) &&
			strings.EqualFold(extraArgs[idx+1], "network_proxy") {
			skipNext = true
			continue
		}
		if (lower == "-c" || lower == "--config") && idx+1 < len(extraArgs) {
			nextLower := strings.ToLower(extraArgs[idx+1])
			if strings.Contains(nextLower, "sandbox_mode") ||
				strings.Contains(nextLower, "approval_policy") ||
				strings.Contains(nextLower, "approvals_reviewer") ||
				strings.Contains(nextLower, "permissions") ||
				strings.Contains(nextLower, "network_proxy") {
				skipNext = true
				continue
			}
		}

		out = append(out, arg)
	}
	return out
}

func hasAnyPrefix(s string, prefixes ...string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// formatControlResponse encodes the shared stream-json control_response protocol used by claude & agy.
func formatControlResponse(req ApprovalRequest, decision ApprovalDecision) string {
	var inner any
	if decision.Allow {
		inp := req.ToolInput
		if len(inp) == 0 {
			inp = json.RawMessage(`{}`)
		}
		inner = map[string]any{
			"behavior":     "allow",
			"updatedInput": inp,
		}
	} else {
		inner = map[string]any{
			"behavior": "deny",
			"message":  decision.Reason,
		}
	}
	payload := map[string]any{
		"type": "control_response",
		"response": map[string]any{
			"subtype":    "success",
			"request_id": req.RequestID,
			"response":   inner,
		},
	}
	b, _ := json.Marshal(payload)
	return string(b) + "\n"
}

func clipToolInput(raw json.RawMessage) json.RawMessage {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	if len(trimmed) <= maxToolInputBytes {
		return json.RawMessage(trimmed)
	}
	truncated, _ := json.Marshal(map[string]any{
		"_truncated": true,
		"bytes":      len(trimmed),
		"preview":    fleet.ClipChars(trimmed, 512),
	})
	return truncated
}

func summarizeApproval(toolName string, rawInput json.RawMessage) string {
	var obj map[string]any
	detail := "{}"
	if err := json.Unmarshal(rawInput, &obj); err == nil && obj != nil {
		for _, k := range []string{"command", "cmd", "file_path", "path", "url"} {
			if s, ok := obj[k].(string); ok && strings.TrimSpace(s) != "" {
				detail = s
				break
			}
		}
		if detail == "{}" && len(rawInput) > 0 {
			detail = string(rawInput)
		}
	} else if len(rawInput) > 0 {
		detail = string(rawInput)
	}
	return toolName + ": " + fleet.ClipChars(strings.TrimSpace(detail), 280)
}

func combinePrompt(spec RunSpec) string {
	if spec.ResumeSessionID == nil && spec.RuntimeContext != nil && strings.TrimSpace(*spec.RuntimeContext) != "" {
		return strings.TrimSpace(*spec.RuntimeContext) + "\n\n---\n\n" + spec.Prompt
	}
	return spec.Prompt
}

func encodeStreamJSONUserPrompt(prompt string) string {
	b, _ := json.Marshal(map[string]any{
		"type": "user",
		"message": map[string]any{
			"role":    "user",
			"content": prompt,
		},
	})
	return string(b) + "\n"
}

func plainStdout(line string) ParsedOutput {
	return ParsedOutput{
		Events: []fleet.SessionEventKind{{
			Kind: fleet.EventStdout,
			Text: fleet.ClipChars(line, maxTailLineChars),
		}},
	}
}

type tailBuffer struct {
	cap        int
	totalBytes int
	lines      []string
}

func newTailBuffer(capLines int) tailBuffer {
	return tailBuffer{cap: capLines, lines: make([]string, 0, capLines)}
}

func (tb *tailBuffer) pushTrimmed(text string) {
	t := strings.TrimSpace(text)
	if t == "" {
		return
	}
	tb.pushClipped(t)
}

func (tb *tailBuffer) pushRaw(line string) {
	if strings.TrimSpace(line) == "" {
		return
	}
	tb.pushClipped(line)
}

func (tb *tailBuffer) pushClipped(text string) {
	clipped := fleet.ClipChars(text, maxTailLineChars)
	for len(tb.lines) >= tb.cap || (tb.totalBytes+len(clipped) > maxTailBytes && len(tb.lines) > 0) {
		evicted := tb.lines[0]
		tb.lines = tb.lines[1:]
		tb.totalBytes -= len(evicted)
	}
	tb.totalBytes += len(clipped)
	tb.lines = append(tb.lines, clipped)
}

func (tb *tailBuffer) join() *string {
	if len(tb.lines) == 0 {
		return nil
	}
	joined := strings.Join(tb.lines, "\n")
	return &joined
}

func jsonString(m map[string]json.RawMessage, keys ...string) (string, bool) {
	for _, k := range keys {
		raw, ok := m[k]
		if !ok {
			continue
		}
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			return s, true
		}
	}
	return "", false
}

func jsonInt64(m map[string]json.RawMessage, keys ...string) (int64, bool) {
	for _, k := range keys {
		raw, ok := m[k]
		if !ok {
			continue
		}
		var n int64
		if err := json.Unmarshal(raw, &n); err == nil {
			return n, true
		}
		var f float64
		if err := json.Unmarshal(raw, &f); err == nil {
			return int64(f), true
		}
	}
	return 0, false
}

func jsonFloat64(m map[string]json.RawMessage, keys ...string) (float64, bool) {
	for _, k := range keys {
		raw, ok := m[k]
		if !ok {
			continue
		}
		var f float64
		if err := json.Unmarshal(raw, &f); err == nil {
			return f, true
		}
	}
	return 0, false
}

func jsonBool(m map[string]json.RawMessage, key string) bool {
	raw, ok := m[key]
	if !ok {
		return false
	}
	var b bool
	_ = json.Unmarshal(raw, &b)
	return b
}
