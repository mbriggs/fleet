package harness

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/mbriggs/fleet/internal/fleet"
)

const (
	claudeToolResultMaxChars = 2000
	claudeFallbackLineCap    = 12
)

// claudeReadOnlyFleetCommands are the fleet subcommands a read-only session may run.
// The daemon still checks each call against the session's capabilities.
var claudeReadOnlyFleetCommands = []string{
	"ask", "doctor", "logs", "memory", "message", "metric", "notifications", "notify", "ops",
	"questions", "report", "routine list", "schedule", "send", "sessions", "status", "summary", "thread", "work",
}

type claudeImpl struct{}

func (claudeImpl) Kind() fleet.HarnessKind                 { return fleet.HarnessClaude }
func (claudeImpl) BinaryName() string                      { return "claude" }
func (claudeImpl) Capabilities() fleet.HarnessCapabilities { return fleet.HarnessClaude.Capabilities() }

func (claudeImpl) BuildHeadless(spec RunSpec) CommandSpec {
	args := []string{"-p", "--output-format", "stream-json", "--verbose"}

	if spec.ResumeSessionID != nil {
		if valid, err := fleet.ValidateNativeSessionID(*spec.ResumeSessionID); err == nil {
			args = append(args, "--resume", valid)
		}
	} else if spec.RuntimeContext != nil && strings.TrimSpace(*spec.RuntimeContext) != "" {
		args = append(args, "--append-system-prompt", *spec.RuntimeContext)
	}

	if spec.Model != nil {
		args = append(args, "--model", *spec.Model)
	}
	if spec.Effort != nil {
		args = append(args, "--effort", *spec.Effort)
	}
	if spec.MaxBudgetUSD != nil && !math.IsNaN(*spec.MaxBudgetUSD) && !math.IsInf(*spec.MaxBudgetUSD, 0) && *spec.MaxBudgetUSD > 0 {
		args = append(args, "--max-budget-usd", fmt.Sprintf("%.2f", *spec.MaxBudgetUSD))
	}

	// Filtered extra_args go BEFORE authoritative permission flags.
	args = append(args, FilterExtraArgs(spec.ExtraArgs, spec.Permissions)...)

	var stdinPayload string
	interactiveStdin := false
	switch spec.Permissions {
	case fleet.PermissionReadOnly:
		args = append(args, claudeReadOnlyArgs(spec.AgentSocket, spec.Workdir)...)
		stdinPayload = spec.Prompt
	case fleet.PermissionWorkspaceWrite:
		args = append(args,
			"--input-format", "stream-json",
			"--permission-mode", "auto",
			"--permission-prompt-tool", "stdio",
		)
		stdinPayload = encodeStreamJSONUserPrompt(spec.Prompt)
		interactiveStdin = true
	case fleet.PermissionFullAccess:
		args = append(args, "--dangerously-skip-permissions")
		stdinPayload = spec.Prompt
	default:
		args = append(args, claudeReadOnlyArgs(spec.AgentSocket, spec.Workdir)...)
		stdinPayload = spec.Prompt
	}

	return CommandSpec{
		Program:          "claude",
		Args:             args,
		StdinPayload:     &stdinPayload,
		Env:              map[string]string{"CLAUDE_CODE_DISABLE_AUTO_MEMORY": "1"},
		InteractiveStdin: interactiveStdin,
	}
}

// claudeReadOnlyArgs limits a session to reading files and, when agentSocket is set, to
// the fleet CLI. --restricted ignores the user's own Bash allow rules, and the sandbox
// blocks writes and every other network destination if a command gets past the allowlist.
// Claude's own temp directory stays writable: its Bash tool saves state there after each
// command, and denying that makes every successful command exit 1.
func claudeReadOnlyArgs(agentSocket, workdir string) []string {
	if agentSocket == "" {
		return []string{"--tools", "Read,Glob,Grep", "--permission-mode", "plan"}
	}
	rules := make([]string, len(claudeReadOnlyFleetCommands))
	for i, name := range claudeReadOnlyFleetCommands {
		rules[i] = "Bash(fleet " + name + " *)"
	}
	denyWrite := []string{workdir}
	if home, err := os.UserHomeDir(); err == nil {
		denyWrite = append(denyWrite, home)
	}
	settings, _ := json.Marshal(map[string]any{
		"sandbox": map[string]any{
			"enabled":                  true,
			"failIfUnavailable":        true,
			"allowUnsandboxedCommands": false,
			"autoAllowBashIfSandboxed": false,
			"network": map[string]any{
				"allowUnixSockets": []string{agentSocket},
				"allowedDomains":   []string{},
			},
			"filesystem": map[string]any{"denyWrite": denyWrite},
		},
	})
	return []string{
		"--restricted",
		"--strict-mcp-config",
		"--tools", "Read,Glob,Grep,Bash",
		"--allowedTools", strings.Join(rules, ","),
		"--permission-mode", "dontAsk",
		"--settings", string(settings),
	}
}

func (claudeImpl) BuildInteractiveAttach(sessionID string) CommandSpec {
	var args []string
	if valid, err := fleet.ValidateNativeSessionID(sessionID); err == nil {
		args = append(args, "--resume", valid)
	}
	return CommandSpec{
		Program: "claude",
		Args:    args,
		Env:     map[string]string{},
	}
}

func (claudeImpl) NewParser(prior PriorUsage) OutputParser {
	return &claudeParser{
		priorCostUSD: prior.CostUSD,
		tail:         newTailBuffer(claudeFallbackLineCap),
	}
}

func (claudeImpl) FormatApprovalResponse(req ApprovalRequest, decision ApprovalDecision) (string, bool) {
	return formatControlResponse(req, decision), true
}

type claudeParser struct {
	priorCostUSD      float64
	tail              tailBuffer
	capturedSessionID bool
}

func (p *claudeParser) ParseLine(line string) ParsedOutput {
	var root map[string]json.RawMessage
	if err := json.Unmarshal([]byte(line), &root); err != nil || root == nil {
		p.tail.pushTrimmed(line)
		return plainStdout(line)
	}

	var out ParsedOutput
	if !p.capturedSessionID {
		if rawID, ok := jsonString(root, "session_id"); ok {
			if valid, err := fleet.ValidateNativeSessionID(rawID); err == nil {
				p.capturedSessionID = true
				out.SessionID = &valid
			}
		}
	}

	typ, _ := jsonString(root, "type")
	switch typ {
	case "assistant":
		p.parseAssistant(root, &out)
	case "user":
		parseClaudeUserToolResults(root, &out)
	case "system":
		parseClaudeSystemEvent(root, &out)
	case "result":
		p.parseResult(root, &out)
	case "control_request":
		parseClaudeControlRequest(root, &out)
	}
	return out
}

func (p *claudeParser) FallbackSummary() *string {
	return p.tail.join()
}

func (p *claudeParser) parseAssistant(root map[string]json.RawMessage, out *ParsedOutput) {
	items := extractMessageContentArray(root)
	for _, item := range items {
		itemType, _ := jsonString(item, "type")
		switch itemType {
		case "text":
			if text, ok := jsonString(item, "text"); ok && strings.TrimSpace(text) != "" {
				p.tail.pushTrimmed(text)
				out.Events = append(out.Events, fleet.SessionEventKind{
					Kind: fleet.EventAssistant,
					Text: text,
				})
			}
		case "tool_use":
			name, ok := jsonString(item, "name")
			if !ok || name == "" {
				name = "tool"
			}
			var idPtr *string
			if id, ok := jsonString(item, "id"); ok {
				idPtr = &id
			}
			out.Events = append(out.Events, fleet.SessionEventKind{
				Kind:  fleet.EventTool,
				ID:    idPtr,
				Name:  name,
				Input: clipToolInput(item["input"]),
			})
		}
	}
}

func (p *claudeParser) parseResult(root map[string]json.RawMessage, out *ParsedOutput) {
	out.TurnCompleted = true
	if res, ok := jsonString(root, "result"); ok {
		if trimmed := strings.TrimSpace(res); trimmed != "" {
			out.FinalSummary = &trimmed
			if jsonBool(root, "is_error") {
				out.ErrorMessage = &trimmed
			}
			out.Events = append(out.Events, fleet.SessionEventKind{
				Kind: fleet.EventResult,
				Text: trimmed,
			})
		}
	}

	hasDeltaCost := false
	if rawModels, ok := root["model_usage_since_last_result"]; ok {
		var models map[string]map[string]json.RawMessage
		if err := json.Unmarshal(rawModels, &models); err == nil && models != nil {
			var sum float64
			for _, m := range models {
				if c, ok := jsonFloat64(m, "costUSD"); ok && !math.IsNaN(c) && !math.IsInf(c, 0) && c >= 0 {
					sum += c
				}
			}
			if !math.IsNaN(sum) && !math.IsInf(sum, 0) && sum >= 0 {
				out.UsageDelta.CostUSD = &sum
				p.priorCostUSD += sum
				hasDeltaCost = true
			}
		}
	}
	if !hasDeltaCost {
		if total, ok := jsonFloat64(root, "total_cost_usd"); ok && !math.IsNaN(total) && !math.IsInf(total, 0) && total >= 0 {
			delta := max(total-p.priorCostUSD, 0.0)
			out.UsageDelta.CostUSD = &delta
			if total > p.priorCostUSD {
				p.priorCostUSD = total
			}
		}
	}

	if turns, ok := jsonInt64(root, "num_turns"); ok {
		out.UsageDelta.Turns = max(turns, 0)
	}

	if rawUsage, ok := root["usage"]; ok {
		var usage map[string]json.RawMessage
		if err := json.Unmarshal(rawUsage, &usage); err == nil && usage != nil {
			baseIn, _ := jsonInt64(usage, "input_tokens")
			cacheCreate, _ := jsonInt64(usage, "cache_creation_input_tokens")
			cacheRead, _ := jsonInt64(usage, "cache_read_input_tokens")
			baseOut, _ := jsonInt64(usage, "output_tokens")
			out.UsageDelta.InputTokens = max(baseIn, 0) + max(cacheCreate, 0) + max(cacheRead, 0)
			out.UsageDelta.OutputTokens = max(baseOut, 0)
		}
	}
}

func parseClaudeControlRequest(root map[string]json.RawMessage, out *ParsedOutput) {
	reqID, ok := jsonString(root, "request_id")
	if !ok || reqID == "" {
		return
	}
	rawReq, ok := root["request"]
	if !ok {
		return
	}
	var req map[string]json.RawMessage
	if err := json.Unmarshal(rawReq, &req); err != nil || req == nil {
		return
	}
	if subtype, _ := jsonString(req, "subtype"); subtype != "can_use_tool" {
		return
	}
	toolName, ok := jsonString(req, "tool_name", "toolName")
	if !ok || toolName == "" {
		toolName = "tool"
	}
	toolInput := req["input"]
	if len(toolInput) == 0 {
		toolInput = req["tool_input"]
	}
	if len(toolInput) == 0 {
		toolInput = json.RawMessage(`{}`)
	}
	out.ApprovalRequests = append(out.ApprovalRequests, ApprovalRequest{
		RequestID: reqID,
		ToolName:  toolName,
		ToolInput: toolInput,
		Summary:   summarizeApproval(toolName, toolInput),
	})
}

func parseClaudeUserToolResults(root map[string]json.RawMessage, out *ParsedOutput) {
	items := extractMessageContentArray(root)
	for _, item := range items {
		if typ, _ := jsonString(item, "type"); typ != "tool_result" {
			continue
		}
		body := extractToolResultText(item["content"])
		chars := utf8.RuneCountInString(body)
		var toolUseID *string
		if id, ok := jsonString(item, "tool_use_id"); ok {
			toolUseID = &id
		}
		out.Events = append(out.Events, fleet.SessionEventKind{
			Kind:      fleet.EventToolResult,
			ToolUseID: toolUseID,
			Text:      fleet.ClipChars(body, claudeToolResultMaxChars),
			IsError:   jsonBool(item, "is_error"),
			Chars:     chars,
		})
	}
}

func parseClaudeSystemEvent(root map[string]json.RawMessage, out *ParsedOutput) {
	if sub, _ := jsonString(root, "subtype"); sub != "compact_boundary" {
		return
	}
	rawMeta := root["compact_metadata"]
	if len(rawMeta) == 0 {
		rawMeta = root["compactMetadata"]
	}
	var meta map[string]json.RawMessage
	_ = json.Unmarshal(rawMeta, &meta)
	trigger := "auto"
	var preTokens *int64
	if meta != nil {
		if t, ok := jsonString(meta, "trigger"); ok && t != "" {
			trigger = t
		}
		if n, ok := jsonInt64(meta, "pre_tokens", "preTokens"); ok {
			preTokens = &n
		}
	}
	out.Events = append(out.Events, fleet.SessionEventKind{
		Kind:      fleet.EventCompaction,
		Trigger:   trigger,
		PreTokens: preTokens,
	})
}

func extractMessageContentArray(root map[string]json.RawMessage) []map[string]json.RawMessage {
	rawMsg, ok := root["message"]
	if !ok {
		return nil
	}
	var msg map[string]json.RawMessage
	if err := json.Unmarshal(rawMsg, &msg); err != nil || msg == nil {
		return nil
	}
	rawContent, ok := msg["content"]
	if !ok {
		return nil
	}
	var items []map[string]json.RawMessage
	if err := json.Unmarshal(rawContent, &items); err != nil {
		return nil
	}
	return items
}

func extractToolResultText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var parts []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &parts); err == nil {
		lines := make([]string, 0, len(parts))
		for _, p := range parts {
			if t, ok := jsonString(p, "text"); ok {
				lines = append(lines, t)
			}
		}
		return strings.Join(lines, "\n")
	}
	return ""
}
