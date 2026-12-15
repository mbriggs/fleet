package harness

import (
	"encoding/json"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/mbriggs/fleet/internal/fleet"
)

const agyMaxStreamedTextBytes = 64 * 1024

type agyImpl struct{}

func (agyImpl) Kind() fleet.HarnessKind                 { return fleet.HarnessAgy }
func (agyImpl) BinaryName() string                      { return "agy" }
func (agyImpl) Capabilities() fleet.HarnessCapabilities { return fleet.HarnessAgy.Capabilities() }

func (agyImpl) BuildHeadless(spec RunSpec) CommandSpec {
	args := []string{"--output-format", "stream-json", "--input-format", "stream-json"}

	if spec.ResumeSessionID != nil {
		if valid, err := fleet.ValidateNativeSessionID(*spec.ResumeSessionID); err == nil {
			args = append(args, "--conversation", valid)
		}
	}
	if spec.Model != nil {
		args = append(args, "--model", *spec.Model)
	}
	if spec.Effort != nil {
		args = append(args, "--effort", *spec.Effort)
	}

	args = append(args, FilterExtraArgs(spec.ExtraArgs, spec.Permissions)...)

	interactiveStdin := false
	switch spec.Permissions {
	case fleet.PermissionReadOnly:
		args = append(args, "--sandbox", "--mode", "plan")
	case fleet.PermissionWorkspaceWrite:
		args = append(args, "--mode", "auto")
		interactiveStdin = true
	case fleet.PermissionFullAccess:
		args = append(args, "--mode", "auto", "--dangerously-skip-permissions")
	default:
		args = append(args, "--sandbox", "--mode", "plan")
	}

	payload := encodeStreamJSONUserPrompt(combinePrompt(spec))
	return CommandSpec{
		Program:          "agy",
		Args:             args,
		StdinPayload:     &payload,
		Env:              map[string]string{},
		InteractiveStdin: interactiveStdin,
	}
}

func (agyImpl) BuildInteractiveAttach(sessionID string) CommandSpec {
	var args []string
	if valid, err := fleet.ValidateNativeSessionID(sessionID); err == nil {
		args = append(args, "--conversation", valid)
	}
	return CommandSpec{
		Program: "agy",
		Args:    args,
		Env:     map[string]string{},
	}
}

func (agyImpl) NewParser(prior PriorUsage) OutputParser {
	return &agyParser{
		seenInput:  prior.InputTokens,
		seenOutput: prior.OutputTokens,
		seenTurns:  prior.Turns,
	}
}

func (agyImpl) FormatApprovalResponse(req ApprovalRequest, decision ApprovalDecision) (string, bool) {
	return formatControlResponse(req, decision), true
}

type agyParser struct {
	seenInput         int64
	seenOutput        int64
	seenTurns         int64
	streamedText      strings.Builder
	capturedSessionID bool
}

func (p *agyParser) ParseLine(line string) ParsedOutput {
	var root map[string]json.RawMessage
	if err := json.Unmarshal([]byte(line), &root); err != nil || root == nil {
		return plainStdout(line)
	}

	var out ParsedOutput
	if cid, ok := jsonString(root, "conversation_id"); ok {
		p.captureSessionID(cid, &out)
	}

	eventName, _ := jsonString(root, "event", "type")
	switch eventName {
	case "step_update":
		p.parseStepUpdate(root, &out)
	case "result":
		p.parseResult(root, &out)
	case "control_request", "permission_request":
		parseAgyApprovalRequest(root, &out)
	}
	return out
}

func (p *agyParser) FallbackSummary() *string {
	trimmed := strings.TrimSpace(p.streamedText.String())
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

func (p *agyParser) captureSessionID(raw string, out *ParsedOutput) {
	if p.capturedSessionID {
		return
	}
	if valid, err := fleet.ValidateNativeSessionID(raw); err == nil {
		p.capturedSessionID = true
		out.SessionID = &valid
	}
}

func (p *agyParser) parseStepUpdate(root map[string]json.RawMessage, out *ParsedOutput) {
	rawStep, ok := root["step_update"]
	if !ok {
		return
	}
	var step map[string]json.RawMessage
	if err := json.Unmarshal(rawStep, &step); err != nil || step == nil {
		return
	}
	if cid, ok := jsonString(step, "conversation_id"); ok {
		p.captureSessionID(cid, out)
	}
	stepType, _ := jsonString(step, "step_type")
	state, _ := jsonString(step, "state")

	if stepType == "tool" && state == "ACTIVE" {
		if toolName, ok := jsonString(step, "tool_name"); ok && toolName != "" {
			var idPtr *string
			if idx, ok := jsonInt64(step, "step_index"); ok {
				s := strconv.FormatInt(idx, 10)
				idPtr = &s
			}
			out.Events = append(out.Events, fleet.SessionEventKind{
				Kind:  fleet.EventTool,
				ID:    idPtr,
				Name:  toolName,
				Input: clipToolInput(step["input"]),
			})
		}
	} else if stepType == "agent_response" {
		if delta, ok := jsonString(step, "text_delta"); ok {
			if p.streamedText.Len() < agyMaxStreamedTextBytes {
				remaining := agyMaxStreamedTextBytes - p.streamedText.Len()
				takeEnd := min(len(delta), remaining)
				for takeEnd > 0 && !utf8.RuneStart(delta[takeEnd-1]) && takeEnd < len(delta) && !utf8.ValidString(delta[:takeEnd]) {
					takeEnd--
				}
				if !utf8.ValidString(delta[:takeEnd]) {
					for takeEnd > 0 && !utf8.ValidString(delta[:takeEnd]) {
						takeEnd--
					}
				}
				p.streamedText.WriteString(delta[:takeEnd])
			}
			out.Events = append(out.Events, fleet.SessionEventKind{
				Kind: fleet.EventAssistantDelta,
				Text: delta,
			})
		}
	}
}

func (p *agyParser) parseResult(root map[string]json.RawMessage, out *ParsedOutput) {
	out.TurnCompleted = true
	rawRes, ok := root["result"]
	if !ok {
		return
	}
	var res map[string]json.RawMessage
	if err := json.Unmarshal(rawRes, &res); err != nil || res == nil {
		return
	}
	if cid, ok := jsonString(res, "conversation_id"); ok {
		p.captureSessionID(cid, out)
	}
	if resp, ok := jsonString(res, "response"); ok {
		if trimmed := strings.TrimSpace(resp); trimmed != "" {
			out.FinalSummary = &trimmed
			if jsonBool(res, "is_error") {
				out.ErrorMessage = &trimmed
			}
			out.Events = append(out.Events, fleet.SessionEventKind{
				Kind: fleet.EventResult,
				Text: trimmed,
			})
		}
	}
	if errMsg, ok := jsonString(res, "error"); ok {
		if trimmed := strings.TrimSpace(errMsg); trimmed != "" {
			out.ErrorMessage = &trimmed
		}
	}
	if cumTurns, ok := jsonInt64(res, "num_turns"); ok {
		cumTurns = max(cumTurns, 0)
		out.UsageDelta.Turns = max(cumTurns-p.seenTurns, 0)
		p.seenTurns = max(p.seenTurns, cumTurns)
	}
	if rawUsage, ok := res["usage"]; ok {
		var usage map[string]json.RawMessage
		if err := json.Unmarshal(rawUsage, &usage); err == nil && usage != nil {
			inTok, _ := jsonInt64(usage, "input_tokens")
			outTok, _ := jsonInt64(usage, "output_tokens")
			thinkTok, _ := jsonInt64(usage, "thinking_tokens")
			cumIn := max(inTok, 0)
			cumOut := max(outTok, 0) + max(thinkTok, 0)
			out.UsageDelta.InputTokens = max(cumIn-p.seenInput, 0)
			out.UsageDelta.OutputTokens = max(cumOut-p.seenOutput, 0)
			p.seenInput = max(p.seenInput, cumIn)
			p.seenOutput = max(p.seenOutput, cumOut)
		}
	}
}

func parseAgyApprovalRequest(root map[string]json.RawMessage, out *ParsedOutput) {
	reqID, ok := jsonString(root, "request_id", "id")
	if !ok || reqID == "" {
		return
	}
	req := root
	if rawReq, ok := root["request"]; ok {
		var nested map[string]json.RawMessage
		if err := json.Unmarshal(rawReq, &nested); err == nil && nested != nil {
			req = nested
		}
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
