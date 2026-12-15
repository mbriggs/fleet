package harness

import (
	"encoding/json"
	"strings"

	"github.com/mbriggs/fleet/internal/fleet"
)

const codexFallbackLineCap = 12

type codexImpl struct{}

func (codexImpl) Kind() fleet.HarnessKind                 { return fleet.HarnessCodex }
func (codexImpl) BinaryName() string                      { return "codex" }
func (codexImpl) Capabilities() fleet.HarnessCapabilities { return fleet.HarnessCodex.Capabilities() }

func (codexImpl) BuildHeadless(spec RunSpec) CommandSpec {
	args := []string{"exec"}

	if spec.ResumeSessionID != nil {
		if valid, err := fleet.ValidateNativeSessionID(*spec.ResumeSessionID); err == nil {
			args = append(args, "resume", "--json")
			args = appendCodexCommonFlags(args, spec)
			args = append(args, valid, "-")
		} else {
			args = append(args, "--json", "-C", spec.Workdir)
			args = appendCodexCommonFlags(args, spec)
			args = append(args, "-")
		}
	} else {
		args = append(args, "--json", "-C", spec.Workdir)
		args = appendCodexCommonFlags(args, spec)
		args = append(args, "-")
	}

	payload := combinePrompt(spec)
	return CommandSpec{
		Program:          "codex",
		Args:             args,
		StdinPayload:     &payload,
		Env:              map[string]string{},
		InteractiveStdin: false,
	}
}

func appendCodexCommonFlags(args []string, spec RunSpec) []string {
	if spec.Model != nil {
		args = append(args, "--model", *spec.Model)
	}
	args = append(args, "--skip-git-repo-check")
	args = append(args, FilterExtraArgs(spec.ExtraArgs, spec.Permissions)...)

	switch spec.Permissions {
	case fleet.PermissionReadOnly:
		args = append(args,
			"-c", "sandbox_mode=read-only",
			"-c", "approval_policy=never",
		)
	case fleet.PermissionWorkspaceWrite:
		args = append(args,
			"-c", "sandbox_mode=workspace-write",
			"-c", "approval_policy=on-request",
			"-c", "approvals_reviewer=auto_review",
		)
	case fleet.PermissionFullAccess:
		args = append(args, "--dangerously-bypass-approvals-and-sandbox")
	}
	return args
}

func (codexImpl) BuildInteractiveAttach(sessionID string) CommandSpec {
	args := []string{"resume"}
	if valid, err := fleet.ValidateNativeSessionID(sessionID); err == nil {
		args = append(args, valid)
	}
	return CommandSpec{
		Program: "codex",
		Args:    args,
		Env:     map[string]string{},
	}
}

func (codexImpl) NewParser(_ PriorUsage) OutputParser {
	return &codexParser{
		tail: newTailBuffer(codexFallbackLineCap),
	}
}

func (codexImpl) FormatApprovalResponse(_ ApprovalRequest, _ ApprovalDecision) (string, bool) {
	return "", false
}

type codexParser struct {
	tail              tailBuffer
	capturedSessionID bool
}

func (p *codexParser) ParseLine(line string) ParsedOutput {
	var root map[string]json.RawMessage
	if err := json.Unmarshal([]byte(line), &root); err != nil || root == nil {
		p.tail.pushTrimmed(line)
		return plainStdout(line)
	}

	var out ParsedOutput
	if !p.capturedSessionID {
		if rawID, ok := jsonString(root, "thread_id", "session_id"); ok {
			if valid, err := fleet.ValidateNativeSessionID(rawID); err == nil {
				p.capturedSessionID = true
				out.SessionID = &valid
			}
		}
	}

	typ, _ := jsonString(root, "type")
	switch typ {
	case "item.completed":
		p.parseItem(root, &out)
	case "turn.completed":
		parseCodexTurnUsage(root, &out)
	case "error":
		parseCodexTopError(root, &out)
	case "turn.failed":
		parseCodexTurnFailed(root, &out)
	}
	return out
}

func (p *codexParser) FallbackSummary() *string {
	return p.tail.join()
}

func (p *codexParser) parseItem(root map[string]json.RawMessage, out *ParsedOutput) {
	rawItem, ok := root["item"]
	if !ok {
		return
	}
	var item map[string]json.RawMessage
	if err := json.Unmarshal(rawItem, &item); err != nil || item == nil {
		return
	}
	itemType, _ := jsonString(item, "type")
	switch itemType {
	case "agent_message":
		if text, ok := jsonString(item, "text"); ok {
			if trimmed := strings.TrimSpace(text); trimmed != "" {
				p.tail.pushTrimmed(trimmed)
				out.FinalSummary = &trimmed
				out.Events = append(out.Events, fleet.SessionEventKind{
					Kind: fleet.EventAssistant,
					Text: trimmed,
				})
			}
		}
	case "command_execution":
		if cmd, ok := jsonString(item, "command"); ok {
			var idPtr *string
			if id, ok := jsonString(item, "id"); ok {
				idPtr = &id
			}
			inp, _ := json.Marshal(map[string]string{"command": cmd})
			out.Events = append(out.Events, fleet.SessionEventKind{
				Kind:  fleet.EventTool,
				ID:    idPtr,
				Name:  "Bash",
				Input: inp,
			})
		}
	case "error":
		if msg, ok := jsonString(item, "message"); ok {
			if trimmed := strings.TrimSpace(msg); trimmed != "" {
				out.ErrorMessage = &trimmed
			}
			out.Events = append(out.Events, fleet.SessionEventKind{
				Kind: fleet.EventWarning,
				Text: msg,
			})
		}
	default:
		if text, ok := jsonString(item, "text"); ok {
			p.tail.pushTrimmed(text)
			out.Events = append(out.Events, fleet.SessionEventKind{
				Kind: fleet.EventStdout,
				Text: text,
			})
		}
	}
}

func parseCodexTurnUsage(root map[string]json.RawMessage, out *ParsedOutput) {
	out.UsageDelta.Turns = 1
	out.TurnCompleted = true
	rawUsage, ok := root["usage"]
	if !ok {
		return
	}
	var usage map[string]json.RawMessage
	if err := json.Unmarshal(rawUsage, &usage); err != nil || usage == nil {
		return
	}
	baseIn, _ := jsonInt64(usage, "input_tokens")
	cacheWrite, _ := jsonInt64(usage, "cache_write_input_tokens")
	baseOut, _ := jsonInt64(usage, "output_tokens")
	reasoning, _ := jsonInt64(usage, "reasoning_output_tokens")
	out.UsageDelta.InputTokens = max(baseIn, 0) + max(cacheWrite, 0)
	out.UsageDelta.OutputTokens = max(baseOut, 0) + max(reasoning, 0)
}

func parseCodexTopError(root map[string]json.RawMessage, out *ParsedOutput) {
	msg, ok := jsonString(root, "message")
	if !ok {
		return
	}
	trimmed := strings.TrimSpace(msg)
	if trimmed == "" {
		return
	}
	out.ErrorMessage = &trimmed
	out.Events = append(out.Events, fleet.SessionEventKind{
		Kind: fleet.EventError,
		Text: trimmed,
	})
}

func parseCodexTurnFailed(root map[string]json.RawMessage, out *ParsedOutput) {
	rawErr, ok := root["error"]
	if !ok {
		return
	}
	var errObj map[string]json.RawMessage
	if err := json.Unmarshal(rawErr, &errObj); err != nil || errObj == nil {
		return
	}
	parseCodexTopError(errObj, out)
}
